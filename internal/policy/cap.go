package policy

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// cap.yaml 是服务器本地的硬上限(cap_cidrs),由运维直接在服务器上改,
// 不走签名下发。agent 每次验签都会重读它;权限必须是 0600——group/other
// 可读即视为被篡改,直接拒绝。
type capFile struct {
	CapCIDRs []string `yaml:"cap_cidrs"`
}

// LoadCap 读取并解析 cap.yaml,校验权限。
func LoadCap(path string) (*Set, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("policy: stat cap file: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("policy: cap file %s must be 0600 (got %o)", path, fi.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("policy: read cap file: %w", err)
	}
	var cf capFile
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&cf); err != nil {
		return nil, fmt.Errorf("policy: parse cap file: %w", err)
	}
	if len(cf.CapCIDRs) == 0 {
		return nil, errors.New("policy: cap file has no cap_cidrs")
	}
	return New(cf.CapCIDRs, nil)
}

// WriteCap 原子写 cap.yaml(0600),供 `zz agent cap set` 使用。
func WriteCap(path string, cidrs []string) error {
	if _, err := New(cidrs, nil); err != nil {
		return err
	}
	buf, err := yaml.Marshal(capFile{CapCIDRs: cidrs})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cap-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(buf); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
