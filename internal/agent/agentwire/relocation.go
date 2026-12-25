package agentwire

import (
	"errors"
	"os"
	"path/filepath"

	"ldp/internal/credential"
)

// RelocateBundledIdentity 仅供原运行账户显式修复已移动安装目录的加密路径绑定。
// 不搜索旧目录、不读取外部身份、不创建根密钥；旧 AAD 必须由原密文认证通过。
func (s *StateStore) RelocateBundledIdentity(previousDirectory string) error {
	if s == nil || !filepath.IsAbs(previousDirectory) || filepath.Clean(previousDirectory) == s.directory {
		return ErrIdentityUnavailable
	}
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	if state, found, err := s.loadState(); err == nil {
		defer state.destroy()
		if found {
			return nil
		}
		return ErrIdentityUnavailable
	}
	// 两侧必须为标准包内身份目录；不能将任意文件的 AAD 引入本机身份。
	for _, directory := range []string{s.directory, previousDirectory} {
		if filepath.Base(directory) != "agent-security" || filepath.Base(filepath.Dir(directory)) != "data" {
			return ErrIdentityUnavailable
		}
	}
	if _, err := os.Lstat(previousDirectory); err == nil || !errors.Is(err, os.ErrNotExist) {
		// 原目录仍存在时不能证明是移动，拒绝把复制的数据变为第二份可启动身份。
		return ErrIdentityUnavailable
	}
	for _, path := range []string{s.statePath, s.rootKeyPath} {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || securePrivatePath(path, false) != nil {
			return ErrIdentityUnavailable
		}
	}
	content, err := os.ReadFile(s.statePath)
	if err != nil {
		return ErrIdentityUnavailable
	}
	defer credential.Zero(content)
	key, err := credential.LoadOrCreateRootKey(s.rootKeyPath, identityRootKeyID)
	if err != nil {
		return ErrIdentityUnavailable
	}
	defer credential.Zero(key)
	state, err := decryptIdentityState(content, key, identityAAD(filepath.Join(previousDirectory, identityStateFileName)))
	if err != nil || !validIdentityState(state) {
		state.destroy()
		return ErrIdentityUnavailable
	}
	defer state.destroy()
	return s.saveState(&state)
}
