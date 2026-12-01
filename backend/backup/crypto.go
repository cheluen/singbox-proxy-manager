package backup

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	formatName        = "spm-backup"
	formatVersion     = 1
	kdfName           = "pbkdf2-sha256"
	defaultIterations = 600000
	maxSessionBytes   = 32 << 20
)

var formatHeader = regexp.MustCompile(`"format"\s*:\s*"spm-backup"`)

type Envelope struct {
	Format     string `json:"format"`
	Version    int    `json:"version"`
	KDF        string `json:"kdf"`
	Iterations int    `json:"iterations"`
	Salt       string `json:"salt"`
	Nonce      string `json:"nonce"`
	Data       string `json:"data"`
}

func (env Envelope) aad() []byte {
	return []byte(fmt.Sprintf("%s\x00%d\x00%s\x00%d\x00%s", env.Format, env.Version, env.KDF, env.Iterations, env.Salt))
}

func newGCM(passphrase string, salt []byte, iterations int) (cipher.AEAD, error) {
	key, err := pbkdf2.Key(sha256.New, passphrase, salt, iterations, 32)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func encrypt(bundle Bundle, passphrase string) ([]byte, error) {
	if err := validatePassphrase(passphrase); err != nil {
		return nil, err
	}
	if bundle.Auth != nil && len(bundle.Auth.Sessions) > 0 {
		auth := *bundle.Auth
		data, err := json.Marshal(auth.Sessions)
		if err != nil {
			return nil, err
		}
		defer clear(data)
		if len(data) > maxSessionBytes {
			return nil, problem(CodeCorruptedSourceData, "认证会话超出备份格式的大小限制")
		}
		if len(auth.Sessions) >= 32 || len(data) >= 32<<10 {
			var compressed bytes.Buffer
			writer := gzip.NewWriter(&compressed)
			if _, err := writer.Write(data); err != nil {
				return nil, err
			}
			if err := writer.Close(); err != nil {
				return nil, err
			}
			auth.Sessions, auth.SessionsGzip = nil, compressed.Bytes()
			bundle.Auth = &auth
		}
	}
	plain, err := json.Marshal(bundle)
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	gcm, err := newGCM(passphrase, salt, defaultIterations)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	encoding := base64.StdEncoding
	env := Envelope{Format: formatName, Version: formatVersion, KDF: kdfName, Iterations: defaultIterations, Salt: encoding.EncodeToString(salt), Nonce: encoding.EncodeToString(nonce)}
	env.Data = encoding.EncodeToString(gcm.Seal(nil, nonce, plain, env.aad()))
	return json.Marshal(env)
}

func Decrypt(data []byte, passphrase string) (*Bundle, error) {
	if err := validatePassphrase(passphrase); err != nil {
		return nil, err
	}
	data = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(data), []byte{0xef, 0xbb, 0xbf}))
	var header struct {
		Format  string          `json:"format"`
		Version json.RawMessage `json:"version"`
	}
	if err := json.Unmarshal(data, &header); err != nil || !utf8.Valid(data) {
		if formatHeader.Match(data) {
			return nil, problem(CodeCorruptedFile, "备份文件损坏或被截断")
		}
		return nil, problem(CodeNotBackupFile, "文件不是 spm 加密备份")
	}
	if header.Format != formatName {
		return nil, problem(CodeNotBackupFile, "文件不是 spm 加密备份")
	}
	var version int
	if json.Unmarshal(header.Version, &version) == nil && version > 0 && version != formatVersion {
		return nil, problem(CodeUnsupportedVersion, "备份版本不兼容，请升级 spm")
	}
	var env Envelope
	if err := json.Unmarshal(data, &env); err != nil || env.Version < 1 || env.KDF == "" {
		return nil, problem(CodeCorruptedFile, "备份头部缺失或无效")
	}
	if env.KDF != kdfName {
		return nil, problem(CodeUnsupportedVersion, "备份格式或密钥派生算法不兼容，请升级 spm")
	}
	if env.Iterations < 100000 || env.Iterations > 10000000 {
		return nil, problem(CodeCorruptedFile, "备份的迭代次数无效")
	}
	encoding := base64.StdEncoding.Strict()
	salt, saltErr := encoding.DecodeString(env.Salt)
	nonce, nonceErr := encoding.DecodeString(env.Nonce)
	ciphertext, dataErr := encoding.DecodeString(env.Data)
	if saltErr != nil || nonceErr != nil || dataErr != nil || len(salt) != 16 || len(nonce) != 12 || len(ciphertext) < 16 {
		return nil, problem(CodeCorruptedFile, "备份的盐、随机数或密文损坏")
	}
	gcm, err := newGCM(passphrase, salt, env.Iterations)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, env.aad())
	if err != nil {
		return nil, problem(CodeInvalidPassphraseOrTampered, "备份口令错误，或文件已被篡改")
	}
	defer clear(plain)
	return decodeBundle(plain)
}

func decodeBundle(plain []byte) (*Bundle, error) {
	var metadata struct {
		Version *int `json:"version"`
	}
	corrupt := problem(CodeCorruptedFile, "备份内部数据损坏")
	if err := json.Unmarshal(plain, &metadata); err != nil || metadata.Version == nil || !utf8.Valid(plain) {
		return nil, corrupt
	}
	if *metadata.Version != formatVersion {
		return nil, problem(CodeUnsupportedVersion, "备份数据版本不兼容，请升级 spm")
	}
	var payload struct {
		Bundle
		Keys *bool `json:"keys"`
	}
	if err := json.Unmarshal(plain, &payload); err != nil || payload.Keys == nil || strings.TrimSpace(payload.App) == "" {
		return nil, corrupt
	}
	bundle := &payload.Bundle
	bundle.Keys = *payload.Keys
	if _, err := time.Parse(time.RFC3339, bundle.Created); err != nil || validateModules(bundle.Modules) != nil || validateRisk(bundle.Modules, bundle.Keys, true) != nil {
		return nil, corrupt
	}
	if (bundle.Auth != nil) != slices.Contains(bundle.Modules, Auth) || (bundle.Settings != nil) != slices.Contains(bundle.Modules, Settings) || len(bundle.Groups) > 0 && !slices.Contains(bundle.Modules, Groups) || len(bundle.Nodes) > 0 && !slices.Contains(bundle.Modules, Nodes) {
		return nil, corrupt
	}
	if bundle.Auth != nil && bundle.Auth.SessionsGzip != nil {
		if bundle.Auth.Sessions != nil || unpackSessions(bundle.Auth) != nil {
			return nil, problem(CodeCorruptedFile, "备份中的压缩会话损坏或超出大小限制")
		}
	}
	return bundle, nil
}

func unpackSessions(auth *AuthRecord) error {
	reader, err := gzip.NewReader(bytes.NewReader(auth.SessionsGzip))
	if err != nil {
		return err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, maxSessionBytes+1))
	defer clear(data)
	if err != nil || len(data) > maxSessionBytes {
		return errors.New("无效的压缩会话")
	}
	if err := json.Unmarshal(data, &auth.Sessions); err != nil || auth.Sessions == nil {
		return errors.New("无效的会话列表")
	}
	auth.SessionsGzip = nil
	return nil
}
