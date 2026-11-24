package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Store 管理 agent 本地配置目录:
//
//	<dir>/v1.json v1.sig v2.json v2.sig ...  历史版本
//	<dir>/current                                 指向当前版本的文本
//
// 状态文件与私钥不同目录;这里只放配置(不含敏感物)。
type Store struct {
	Dir string
}

// NewStore 创建 store。dir 空时用默认 /var/lib/zz-agent。
func NewStore(dir string) *Store {
	if dir == "" {
		dir = "/var/lib/zz-agent"
	}
	return &Store{Dir: dir}
}

// LoadLatest 读取 current 指向的最新配置(未验签,由调用方 VerifyBlob)。
// 无配置返回 ErrNoConfig。
func (st *Store) LoadLatest() (blob, sig []byte, version uint64, err error) {
	cur, err := os.ReadFile(filepath.Join(st.Dir, "current"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, 0, ErrNoConfig
		}
		return nil, nil, 0, err
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(cur)), 10, 64)
	if err != nil || v == 0 {
		return nil, nil, 0, fmt.Errorf("config: bad current pointer %q", string(cur))
	}
	blob, err = os.ReadFile(filepath.Join(st.Dir, fmt.Sprintf("v%d.json", v)))
	if err != nil {
		return nil, nil, 0, err
	}
	sig, err = os.ReadFile(filepath.Join(st.Dir, fmt.Sprintf("v%d.sig", v)))
	if err != nil {
		return nil, nil, 0, err
	}
	return blob, sig, v, nil
}

// Store 原子落盘一个版本并推进 current:tmp+fsync+rename。
func (st *Store) Store(version uint64, blob, sig []byte) error {
	if err := os.MkdirAll(st.Dir, 0o700); err != nil {
		return err
	}
	jsonPath := filepath.Join(st.Dir, fmt.Sprintf("v%d.json", version))
	sigPath := filepath.Join(st.Dir, fmt.Sprintf("v%d.sig", version))
	if err := writeFileAtomic(jsonPath, blob, 0o600); err != nil {
		return err
	}
	if err := writeFileAtomic(sigPath, sig, 0o600); err != nil {
		return err
	}
	curPath := filepath.Join(st.Dir, "current")
	return writeFileAtomic(curPath, []byte(strconv.FormatUint(version, 10)+"\n"), 0o600)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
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
