package agentwire

import (
	"errors"
	"os"
	"path/filepath"

	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/servertrust"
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
	previousBundle := filepath.Dir(filepath.Dir(previousDirectory))
	currentBundle := filepath.Dir(filepath.Dir(s.directory))
	if state.CAFile == filepath.Join(previousBundle, servertrust.LegacyFileName) || state.CAFile == filepath.Join(previousBundle, servertrust.FileName) {
		candidate := filepath.Join(currentBundle, filepath.Base(state.CAFile))
		if _, _, err := servertrust.Read(candidate); err != nil {
			return errors.New("原包内信任材料不可核对，身份路径未迁移")
		}
		state.CAFile = candidate
	}
	return s.saveState(&state)
}

// MigrateServerCA 只在安装器已准备同目录、同一公钥的新名称后更新加密身份中的路径。
// 机器凭据、节点、关联请求、运行时配置及日志队列保持；自定义信任路径不自动迁移。
func (s *StateStore) MigrateServerCA(bundleDirectory string) error {
	if s == nil || !filepath.IsAbs(bundleDirectory) {
		return ErrIdentityUnavailable
	}
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	state, found, err := s.loadState()
	if err != nil || !found {
		return err
	}
	defer state.destroy()
	oldPath := filepath.Join(bundleDirectory, servertrust.LegacyFileName)
	if state.CAFile != oldPath {
		return nil
	}
	newPath := filepath.Join(bundleDirectory, servertrust.FileName)
	legacy, _, err := servertrust.Read(oldPath)
	if err != nil {
		return ErrIdentityUnavailable
	}
	current, _, err := servertrust.Read(newPath)
	if err != nil || servertrust.SameAuthority(legacy, current) != nil {
		return ErrIdentityUnavailable
	}
	state.CAFile = newPath
	return s.saveState(&state)
}
