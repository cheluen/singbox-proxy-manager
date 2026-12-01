package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func DefaultFilename(now time.Time) string {
	return "spm-" + now.Format(time.DateOnly) + ".spm-backup"
}

func WriteFileAtomic(targetPathOrDir string, data []byte, now time.Time) (string, error) {
	target := targetPathOrDir
	if target == "" {
		target = DefaultFilename(now)
	} else if info, err := os.Stat(target); err == nil && info.IsDir() {
		target = filepath.Join(target, DefaultFilename(now))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".spm-backup-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return "", err
	}
	ext := filepath.Ext(target)
	for number := 1; ; number++ {
		candidate := target
		if number > 1 {
			candidate = fmt.Sprintf("%s-%d%s", strings.TrimSuffix(target, ext), number, ext)
		}
		err := os.Link(tmp.Name(), candidate)
		if errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EPERM) {
			var reservation *os.File
			reservation, err = os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err == nil {
				err = reservation.Close()
				if err == nil {
					err = os.Rename(tmp.Name(), candidate)
				}
				if err != nil {
					_ = os.Remove(candidate)
				}
			}
		}
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		return candidate, nil
	}
}

func SaveRuntimeConfig(path string, now time.Time) (string, error) {
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer clear(content)
	dir := filepath.Join(filepath.Dir(path), "backups")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return WriteFileAtomic(filepath.Join(dir, "config-before-import-"+now.Format("20060102-150405")+".json"), content, now)
}
