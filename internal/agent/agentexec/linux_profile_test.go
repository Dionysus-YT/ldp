//go:build linux

package agentexec

import (
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestLinux两架构三类工具使用官方参数和确定类路径(t *testing.T) {
	workspace, security := directJavaWorkspace(t)
	home := filepath.Join(t.TempDir(), "tool space 中文")
	for _, name := range []string{"a.jar", "nested/b.jar", "ob-loader-dumper-4.3.5-RELEASE.jar", "z.jar"} {
		path := filepath.Join(home, "lib", name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("synthetic jar bytes"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, architecture := range []string{"amd64", "arm64"} {
		for _, tool := range []string{"OBDUMPER", "OBLOADER", "OBLOADER_DIRECT_LOAD"} {
			for _, update := range []int{291, 491} {
				t.Run(architecture+"/"+tool+"/"+strconv.Itoa(update), func(t *testing.T) {
					profile, err := toolReplicaArguments(workspace, home, security, tool, update, "linux", architecture)
					if err != nil {
						t.Fatal(err)
					}
					for _, prefix := range []string{"-Dhadoop.home.dir=", "-Dobproxy.configurationFile=", "-Ddecrypt.configurationFile=", "-XX:CICompilerCount=", "-XX:ParallelGCThreads="} {
						if slices.ContainsFunc(profile, func(value string) bool { return strings.HasPrefix(value, prefix) }) {
							t.Fatal("Linux 混入 Windows 或实验性配置", prefix)
						}
					}
					for _, expected := range []string{"-Dsecurity.configurationFile=" + security, "-Djava.io.tmpdir=" + workspace.RuntimeDirectory(), "-XX:HeapDumpPath=" + workspace.RawLogDirectory()} {
						if !slices.Contains(profile, expected) {
							t.Fatal("任务私有材料配置缺失", expected)
						}
					}
					if slices.Contains(profile, "-XX:+UseConcMarkSweepGC") != (update < 300) || slices.Contains(profile, "-XX:+UseG1GC") != (update >= 300) {
						t.Fatal("Java 8 GC 分支错误")
					}
					index := slices.Index(profile, "-classpath")
					if index < 0 || index+2 != len(profile)-1 {
						t.Fatal("主类或类路径装配错误")
					}
					paths := strings.Split(profile[index+1], ":")
					want := []string{filepath.Join(home, "lib", "a.jar"), filepath.Join(home, "lib", "nested", "b.jar"), filepath.Join(home, "lib", "ob-loader-dumper-4.3.5-RELEASE.jar"), filepath.Join(home, "lib", "z.jar"), filepath.Join(home, "conf")}
					if tool == "OBLOADER_DIRECT_LOAD" {
						want = append([]string{want[2], want[0], want[1], want[3], want[4]}, workspace.RuntimeDirectory())
						if !slices.Contains(profile, "-Dlogging.config.com.alipay.remoting=direct-load-log4j2.xml") {
							t.Fatal("旁路日志未绑定受控资源")
						}
					}
					if !reflect.DeepEqual(paths, want) {
						t.Fatal("类路径不确定或包含工作目录", paths)
					}
					if tool == "OBDUMPER" {
						if profile[len(profile)-1] != obdumperMainClass || !slices.Contains(profile, "-Denable.definer=true") || slices.Contains(profile, "-Drebalance.import=true") {
							t.Fatal("导出能力配置混用")
						}
					} else {
						if profile[len(profile)-1] != obloaderMainClass || !slices.Contains(profile, "-Drebalance.import=true") || slices.ContainsFunc(profile, func(value string) bool {
							return strings.HasPrefix(value, "-Dupload.") || strings.HasPrefix(value, "-Denable.table.")
						}) {
							t.Fatal("导入混入导出属性")
						}
					}
					for _, argument := range profile {
						if value, found := strings.CutPrefix(argument, "-Dlog4j.configurationFile="); found {
							parsed, err := url.Parse(value)
							if err != nil || parsed.Scheme != "file" || strings.Contains(value, " ") {
								t.Fatal("配置 URL 未编码路径")
							}
						}
					}
				})
			}
		}
	}
}

func TestLinux类路径拒绝空包链接与分隔符注入(t *testing.T) {
	workspace, security := directJavaWorkspace(t)
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "lib"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := linuxToolReplicaArguments(workspace, home, security, "OBDUMPER", 491); err == nil {
		t.Fatal("空工具包未拒绝")
	}
	outside := filepath.Join(t.TempDir(), "outside.jar")
	if err := os.WriteFile(outside, []byte("synthetic outside jar"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "lib", "linked.jar")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := linuxToolClasspath(home); err == nil {
		t.Fatal("类路径跟随了包外链接")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "lib", "injected:extra.jar"), []byte("synthetic invalid name"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := linuxToolClasspath(home); err == nil {
		t.Fatal("类路径分隔符未拒绝")
	}
}
