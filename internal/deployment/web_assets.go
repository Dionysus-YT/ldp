package deployment

import (
	"bytes"
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

var versionedWebAsset = regexp.MustCompile(`-[0-9A-Za-z_-]{8}\.[A-Za-z0-9]+$`)

// webAssetHandler 只缓存构建生成的带内容哈希资源。HTML、API 和用户下载仍由原处理器控制缓存。
func webAssetHandler(root http.FileSystem) http.Handler {
	fallback := http.FileServer(root)
	var compressed sync.Map
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := path.Base(r.URL.Path)
		if path.Dir(r.URL.Path) != "/assets" || !versionedWebAsset.MatchString(name) {
			fallback.ServeHTTP(w, r)
			return
		}
		file, err := root.Open(r.URL.Path)
		if err != nil {
			fallback.ServeHTTP(w, r)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			fallback.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		extension := path.Ext(name)
		if (extension == ".js" || extension == ".css") && info.Size() >= 1024 && info.Size() <= 4<<20 {
			w.Header().Add("Vary", "Accept-Encoding")
			if acceptsAssetGzip(r.Header.Get("Accept-Encoding")) {
				// 每个构建文件按需压缩一次，同一文件的并发首请求共享结果。
				entry, _ := compressed.LoadOrStore(name, sync.OnceValues(func() ([]byte, error) { return gzipWebAsset(file) }))
				if encoded, err := entry.(func() ([]byte, error))(); err == nil {
					w.Header().Set("Content-Encoding", "gzip")
					w.Header().Set("Content-Type", mime.TypeByExtension(extension))
					http.ServeContent(w, r, name, info.ModTime(), bytes.NewReader(encoded))
					return
				}
				if _, err := file.Seek(0, io.SeekStart); err != nil {
					fallback.ServeHTTP(w, r)
					return
				}
			}
		}
		http.ServeContent(w, r, name, info.ModTime(), file)
	})
}

func gzipWebAsset(file io.Reader) ([]byte, error) {
	var compressed bytes.Buffer
	writer, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	_, copyErr := io.Copy(writer, file)
	closeErr := writer.Close()
	if copyErr != nil {
		return nil, copyErr
	}
	return compressed.Bytes(), closeErr
}

func acceptsAssetGzip(value string) bool {
	wildcard := false
	for part := range strings.SplitSeq(value, ",") {
		coding, parameters, _ := strings.Cut(part, ";")
		coding = strings.TrimSpace(coding)
		if !strings.EqualFold(coding, "gzip") && coding != "*" {
			continue
		}
		quality := 1.0
		if parameters != "" {
			key, raw, ok := strings.Cut(strings.TrimSpace(parameters), "=")
			q, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
			if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") || err != nil || !(q >= 0 && q <= 1) {
				q = 0
			}
			quality = q
		}
		if coding == "*" {
			wildcard = quality > 0
		} else {
			return quality > 0
		}
	}
	return wildcard
}
