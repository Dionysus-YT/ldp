package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"ob-data-orch/internal/servertrust"
)

// prepareBundledTrustMigration 由本机安装入口在服务停止时运行，只处理公开 CA 和包配置。
// 该阶段不打开身份密文，Linux 可由管理员执行；身份路径随后由原服务账户更新。
func prepareBundledTrustMigration(directory, source string) error {
	configPath := filepath.Join(directory, agentBundleConfigFileName)
	info, err := os.Lstat(configPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 4096 {
		return errors.New("Agent 信任迁移配置无效")
	}
	content, err := os.ReadFile(configPath)
	if err != nil {
		return errors.New("Agent 信任迁移配置不可读")
	}
	var bundle bundledAgentConfig
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&bundle) != nil || decoder.Decode(&struct{}{}) != io.EOF || bundle.FormatVersion != "agent-bundle-config-v1" {
		return errors.New("Agent 信任迁移配置无效")
	}
	if bundle.ControlPlaneCAFile != servertrust.LegacyFileName && bundle.ControlPlaneCAFile != servertrust.FileName {
		// 非标准自定义 CA 不属于本轮名称迁移，仍由原配置选择。
		return nil
	}
	oldPath := filepath.Join(directory, servertrust.LegacyFileName)
	newPath := filepath.Join(directory, servertrust.FileName)
	if bundle.ControlPlaneCAFile == servertrust.FileName {
		if _, err := os.Lstat(oldPath); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return errors.New("Agent 原信任文件不可核对")
		}
	}
	legacy, oldContent, err := servertrust.Read(oldPath)
	if err != nil {
		return err
	}
	oldInfo, err := os.Lstat(oldPath)
	if err != nil {
		return errors.New("Agent 原信任文件不可核对")
	}
	chosen := oldContent
	if source != "" {
		if !filepath.IsAbs(source) || filepath.Clean(source) == filepath.Clean(directory) {
			return errors.New("Agent 信任来源目录无效")
		}
		candidate := filepath.Join(source, servertrust.FileName)
		if _, err := os.Lstat(candidate); err == nil {
			certificate, body, err := servertrust.Read(candidate)
			if err != nil || certificate.Subject.CommonName != servertrust.CommonName {
				return errors.New("Agent 升级包信任名称无效")
			}
			if servertrust.SameAuthority(legacy, certificate) != nil {
				return errors.New("Agent 升级包信任公钥不匹配")
			}
			chosen = body
		} else if !errors.Is(err, os.ErrNotExist) {
			return errors.New("Agent 升级包信任不可核对")
		}
	}
	if _, err := os.Lstat(newPath); err == nil {
		certificate, current, err := servertrust.Read(newPath)
		if err != nil || servertrust.SameAuthority(legacy, certificate) != nil {
			return errors.New("Agent 新旧信任不匹配")
		}
		if source == "" || bytes.Equal(chosen, oldContent) {
			chosen = current
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("Agent 新信任路径不可核对")
	}
	if err := replacePublicBundleFile(newPath, chosen, oldInfo.Mode().Perm()); err != nil {
		return err
	}
	if bundle.ControlPlaneCAFile == servertrust.FileName {
		return nil
	}
	// 只更新该 JSON 字段，保留已有能力开关、地址、身份目录和其余表示。
	var fields map[string]json.RawMessage
	if json.Unmarshal(content, &fields) != nil {
		return errors.New("Agent 信任迁移配置无效")
	}
	fields["controlPlaneCaFile"], _ = json.Marshal(servertrust.FileName)
	updated, err := json.Marshal(fields)
	if err != nil {
		return errors.New("Agent 信任迁移配置无法编码")
	}
	return replacePublicBundleFile(configPath, updated, info.Mode().Perm())
}

func replacePublicBundleFile(path string, content []byte, mode os.FileMode) error {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("Agent 公开配置目标无效")
		}
		if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, content) {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("Agent 公开配置目标不可读")
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".ldp-trust-*")
	if err != nil {
		return errors.New("Agent 公开信任配置无法准备，请使用安装目录的管理员入口")
	}
	defer os.Remove(temporary.Name())
	if temporary.Chmod(mode) != nil {
		_ = temporary.Close()
		return errors.New("Agent 公开信任配置权限无法保留")
	}
	if _, err := temporary.Write(content); err != nil {
		_ = temporary.Close()
		return errors.New("Agent 公开信任配置无法写入")
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return errors.New("Agent 公开信任配置无法同步")
	}
	if err := temporary.Close(); err != nil {
		return errors.New("Agent 公开信任配置无法关闭")
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return errors.New("Agent 公开信任配置无法更新")
	}
	return nil
}
