package deployment

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const installerPrefix = "/downloads/"

// 与发布脚本共用固定文件清单；清单不从运行目录或请求加载。
//
//go:embed installers.json
var installerManifest []byte

var installerFiles = func() map[string]struct{ Size int64 } {
	var files map[string]struct{ Size int64 }
	if err := json.Unmarshal(installerManifest, &files); err != nil {
		panic(err)
	}
	return files
}()

func installerReady(directory, name string) bool {
	spec, ok := installerFiles[name]
	if !ok {
		return false
	}
	info, err := os.Lstat(filepath.Join(directory, name))
	return err == nil && info.Mode().IsRegular() && spec.Size > 0 && info.Size() == spec.Size
}

// 复用浏览器登录和 GET/HEAD 边界，不代理外部地址，不列出目录中的其他文件。
func serveInstaller(w http.ResponseWriter, r *http.Request, directory string) {
	name := strings.TrimPrefix(r.URL.Path, installerPrefix)
	root, err := os.Lstat(directory)
	available := err == nil && root.IsDir()
	if name == "index.json" {
		names := []string{}
		if available {
			for file := range installerFiles {
				if installerReady(directory, file) {
					names = append(names, file)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(names)
		}
		return
	}
	if !available || !installerReady(directory, name) {
		http.NotFound(w, r)
		return
	}
	file, err := os.OpenInRoot(directory, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeContent(w, r, name, info.ModTime(), file)
}
