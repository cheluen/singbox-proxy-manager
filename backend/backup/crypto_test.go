package backup

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func testBundle(modules ...string) Bundle {
	return Bundle{Version: 1, Created: "2026-01-02T03:04:05Z", App: "1.0.0", Keys: true, Modules: modules}
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	var typed *BackupError
	if !errors.As(err, &typed) || typed.Code != code {
		t.Fatalf("错误 %v，应为 %s", err, code)
	}
}

func TestEnvelopeAuthenticationAndClassification(t *testing.T) {
	bundle := testBundle(Nodes)
	const passphrase = "  测试口令  "
	data, err := encrypt(bundle, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	withBOM := append([]byte(" \n\xef\xbb\xbf \t"), data...)
	roundTrip, err := Decrypt(append(withBOM, '\n'), passphrase)
	if err != nil || !reflect.DeepEqual(bundle, *roundTrip) {
		t.Fatalf("往返失败 %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || len(fields) != 7 {
		t.Fatal("信封字段数量不符")
	}
	var env Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatal(err)
	}
	decode := func(value string) []byte {
		data, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if env.Iterations != 600000 || len(decode(env.Salt)) != 16 || len(decode(env.Nonce)) != 12 {
		t.Fatal("默认加密参数无效")
	}
	gcm, err := newGCM(passphrase, decode(env.Salt), env.Iterations)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Envelope){func(e *Envelope) { e.Format += "x" }, func(e *Envelope) { e.Version++ }, func(e *Envelope) { e.KDF += "x" }, func(e *Envelope) { e.Iterations++ }, func(e *Envelope) { e.Salt = base64.StdEncoding.EncodeToString(make([]byte, 16)) }} {
		mutated := env
		change(&mutated)
		if _, err := gcm.Open(nil, decode(env.Nonce), decode(env.Data), mutated.aad()); err == nil {
			t.Fatal("篡改的头部通过 AAD 校验")
		}
	}
	for _, test := range []struct {
		name   string
		change func(*Envelope)
		code   string
	}{
		{"格式", func(e *Envelope) { e.Format = "other" }, CodeNotBackupFile},
		{"版本缺失", func(e *Envelope) { e.Version = 0 }, CodeCorruptedFile},
		{"未来版本", func(e *Envelope) { e.Version = 2 }, CodeUnsupportedVersion},
		{"算法缺失", func(e *Envelope) { e.KDF = "" }, CodeCorruptedFile},
		{"未来算法", func(e *Envelope) { e.KDF = "new-kdf" }, CodeUnsupportedVersion},
		{"迭代太少", func(e *Envelope) { e.Iterations = 99999 }, CodeCorruptedFile},
		{"迭代太多", func(e *Envelope) { e.Iterations = 10000001 }, CodeCorruptedFile},
		{"篡改迭代", func(e *Envelope) { e.Iterations = 100001 }, CodeInvalidPassphraseOrTampered},
		{"盐长度", func(e *Envelope) { e.Salt = "AQ==" }, CodeCorruptedFile},
		{"篡改盐", func(e *Envelope) { e.Salt = base64.StdEncoding.EncodeToString(make([]byte, 16)) }, CodeInvalidPassphraseOrTampered},
		{"随机数长度", func(e *Envelope) { e.Nonce = "AQ==" }, CodeCorruptedFile},
		{"错误编码", func(e *Envelope) { e.Data = "*****" }, CodeCorruptedFile},
		{"密文长度", func(e *Envelope) { e.Data = "AQ==" }, CodeCorruptedFile},
		{"篡改密文", func(e *Envelope) {
			ciphertext := decode(e.Data)
			ciphertext[0] ^= 1
			e.Data = base64.StdEncoding.EncodeToString(ciphertext)
		}, CodeInvalidPassphraseOrTampered},
	} {
		t.Run(test.name, func(t *testing.T) {
			mutated := env
			test.change(&mutated)
			data, _ := json.Marshal(mutated)
			_, err := Decrypt(data, passphrase)
			requireCode(t, err, test.code)
		})
	}
	for _, input := range []string{"not-json", `{"missing":"format"}`, `[]`} {
		_, err := Decrypt([]byte(input), passphrase)
		requireCode(t, err, CodeNotBackupFile)
	}
	_, err = Decrypt(data[:len(data)-5], passphrase)
	for _, future := range []string{`{"format":"spm-backup","version":2}`, `{"format":"spm-backup","version":2,"kdf":{"type":"new"},"iterations":[]}`} {
		_, versionErr := Decrypt([]byte(future), passphrase)
		requireCode(t, versionErr, CodeUnsupportedVersion)
	}
	requireCode(t, err, CodeCorruptedFile)
	_, err = Decrypt(data, "测试口令")
	requireCode(t, err, CodeInvalidPassphraseOrTampered)
	_, err = Decrypt(data, " \n")
	requireCode(t, err, CodeInvalidRequest)
	for _, test := range []struct {
		plain string
		code  string
	}{
		{`{`, CodeCorruptedFile},
		{`{"version":3}`, CodeUnsupportedVersion},
		{`{"version":2,"keys":{"mode":"future"}}`, CodeUnsupportedVersion},
		{`{"version":1,"keys":[],"created":"2026-01-02T03:04:05Z","app":"1","modules":["nodes"]}`, CodeCorruptedFile},
		{`{"version":1,"created":"2026-01-02T03:04:05Z","app":"1","modules":["nodes"]}`, CodeCorruptedFile},
		{`{"version":1,"keys":false,"app":"1","modules":["auth"]}`, CodeCorruptedFile},
	} {
		modified := env
		modified.Data = base64.StdEncoding.EncodeToString(gcm.Seal(nil, decode(env.Nonce), []byte(test.plain), env.aad()))
		encoded, _ := json.Marshal(modified)
		_, err := Decrypt(encoded, passphrase)
		requireCode(t, err, test.code)
	}
}

func TestSessionGzipRoundTripAndLimit(t *testing.T) {
	bundle := testBundle(Auth)
	bundle.Auth = &AuthRecord{}
	for index := range 32 {
		bundle.Auth.Sessions = append(bundle.Auth.Sessions, SessionRecord{TokenHash: fmt.Sprint(index)})
	}
	data, err := encrypt(bundle, "口令")
	if err != nil {
		t.Fatal(err)
	}
	var env Envelope
	json.Unmarshal(data, &env)
	salt, _ := base64.StdEncoding.DecodeString(env.Salt)
	nonce, _ := base64.StdEncoding.DecodeString(env.Nonce)
	ciphertext, _ := base64.StdEncoding.DecodeString(env.Data)
	gcm, err := newGCM("口令", salt, env.Iterations)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, env.aad())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(plain, []byte(`"sessions_gzip"`)) || bytes.Contains(plain, []byte(`"sessions":`)) {
		t.Fatal("未使用压缩会话")
	}
	restored, err := decodeBundle(plain)
	if err != nil || !reflect.DeepEqual(restored.Auth, bundle.Auth) {
		t.Fatalf("压缩往返 %v", err)
	}
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	chunk := make([]byte, 32<<10)
	for range maxSessionBytes/len(chunk) + 1 {
		writer.Write(chunk)
	}
	writer.Close()
	for _, damaged := range [][]byte{compressed.Bytes(), []byte("xx")} {
		bundle.Auth = &AuthRecord{SessionsGzip: damaged}
		encoded, _ := json.Marshal(bundle)
		_, err := decodeBundle(encoded)
		requireCode(t, err, CodeCorruptedFile)
	}
}

func TestWriteFileAtomicCollision(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if DefaultFilename(now) != "spm-2026-01-02.spm-backup" {
		t.Fatal(DefaultFilename(now))
	}
	for index, target := range []string{"", dir, filepath.Join(dir, DefaultFilename(now))} {
		path, err := WriteFileAtomic(target, []byte(fmt.Sprint(index)), now)
		if err != nil {
			t.Fatal(err)
		}
		want := DefaultFilename(now)
		if index > 0 {
			want = fmt.Sprintf("spm-2026-01-02-%d.spm-backup", index+1)
		}
		if filepath.Base(path) != want {
			t.Fatal(path)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatal("文件权限错误")
		}
	}
	var workers sync.WaitGroup
	for index := range 10 {
		workers.Go(func() {
			_, err := WriteFileAtomic(dir, []byte(fmt.Sprint(index)), now)
			if err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	entries, _ := os.ReadDir(dir)
	original, _ := os.ReadFile(DefaultFilename(now))
	if len(entries) != 13 || string(original) != "0" {
		t.Fatalf("文件数 %d，初始文件 %q", len(entries), original)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			t.Fatal("残留临时文件")
		}
	}
}
