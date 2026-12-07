package agentexec

import (
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"ob-data-orch/internal/credential"
)

// linuxToolReplicaArguments 复刻 4.3.5 Linux 默认分支，不继承实验性调参或宿主 JVM 参数。
// 类路径固定为排序后的包内 JAR 和 conf，排除当前目录与 Windows Hadoop 属性。
func linuxToolReplicaArguments(workspace credential.Workspace, toolHome, security, tool string, update int) ([]string, error) {
	if !filepath.IsAbs(toolHome) || strings.ContainsAny(toolHome, "\x00:") || update < 0 || !workspace.OwnsSecurityConfiguration(security) {
		return nil, ErrDirectJavaLaunchInvalid
	}
	runtimeDirectory, err := controlledRuntimeDirectory(workspace)
	if err != nil {
		return nil, err
	}
	classpath, err := linuxToolClasspath(toolHome)
	if err != nil {
		return nil, err
	}
	gc := "-XX:+UseG1GC"
	if update < 300 {
		gc = "-XX:+UseConcMarkSweepGC"
	}
	profile := []string{
		"-server", "-Xms4G", "-Xmx4G", "-XX:MetaspaceSize=128M", "-XX:MaxMetaspaceSize=128M", "-Xss512K",
		gc, "-Xnoclassgc", "-XX:MaxGCPauseMillis=50", "-XX:+HeapDumpOnOutOfMemoryError", "-XX:HeapDumpPath=" + workspace.RawLogDirectory(),
		"-Dfile.encoding=UTF-8", "-Dsun.stdout.encoding=UTF-8", "-Dsun.stderr.encoding=UTF-8", "-Djava.io.tmpdir=" + runtimeDirectory,
		"-Dpicocli.usage.width=180",
	}
	mainClass := obloaderMainClass
	switch tool {
	case "", "OBDUMPER":
		mainClass = obdumperMainClass
		profile = append(profile, "-Denable.parallel.write=false", "-Dskip.tableName.check=false", "-Dupload.buffer.type=disk", "-Dupload.buffer.size=67108864", "-Dupload.active.blocks=2", "-Dupload.disable.chunked.encoding=false", "-Denable.definer=true", "-DsqlMonitor.slowSql.threshold=3000", "-Denable.table.index=true", "-Denable.table.comment=true", "-Denable.table.column.comment=true")
	case "OBLOADER", "OBLOADER_DIRECT_LOAD":
		profile = append(profile, "-Dfs.page=1048576", "-Dfile.split=SAFE", "-Ddry.run=false", "-Drebalance.import=true")
	default:
		return nil, ErrDirectJavaLaunchInvalid
	}
	profile = append(profile, "-DsqlMonitor.enabled=true", "-Dtool.base.dir="+toolHome,
		"-Dsession.configurationFile="+filepath.Join(toolHome, "conf", "session.config.json"), "-Dsecurity.configurationFile="+security,
		"-Dlog4j.output="+workspace.RawLogDirectory(), "-Dlog4j2.formatMsgNoLookups=true", "-Dlog4j.configurationFile="+configurationURL(filepath.Join(toolHome, "conf", "log4j2.xml")),
		"-classpath", strings.Join(classpath, ":"), mainClass)
	if tool == "OBLOADER_DIRECT_LOAD" {
		return isolateDirectLoadProfile(workspace, toolHome, profile, ":")
	}
	return profile, nil
}

// linuxToolClasspath 对应官方递归排序的 JAR 清单；链接及无法在类路径中表示的名称直接拒绝。
func linuxToolClasspath(toolHome string) ([]string, error) {
	lib := filepath.Join(toolHome, "lib")
	info, err := os.Lstat(lib)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, ErrDirectJavaLaunchInvalid
	}
	var jars []string
	err = filepath.WalkDir(lib, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.Type()&os.ModeSymlink != 0 || strings.ContainsAny(path, "\x00:\r\n") {
			return ErrDirectJavaLaunchInvalid
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".jar") {
			if !entry.Type().IsRegular() {
				return ErrDirectJavaLaunchInvalid
			}
			jars = append(jars, path)
		}
		return nil
	})
	if err != nil || len(jars) == 0 {
		return nil, ErrDirectJavaLaunchInvalid
	}
	sort.Strings(jars)
	return append(jars, filepath.Join(toolHome, "conf")), nil
}

// configurationURL 为 JVM 配置生成文件 URL，保留含空格及非 ASCII 路径的语义。
func configurationURL(path string) string {
	value := filepath.ToSlash(path)
	if !strings.HasPrefix(value, "/") {
		value = "/" + value
	}
	return (&url.URL{Scheme: "file", Path: value}).String()
}
