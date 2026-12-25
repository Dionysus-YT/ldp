package deployment

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckStopped拒绝占用端口并允许已释放端口(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	directory := t.TempDir()
	writeTestListenSettings(t, directory, testSettings(t), listener.Addr().String())
	if CheckStopped(directory) == nil {
		t.Fatal("端口仍被占用时允许替换程序")
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if err := CheckStopped(directory); err != nil {
		t.Fatal("已释放的本机端口未通过核验")
	}
}

// writeTestListenSettings 只把回环监听写入临时配置，覆盖首次安装生成的生产监听地址。
func writeTestListenSettings(t *testing.T, directory string, settings Settings, address string) {
	t.Helper()
	host, _, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" {
		t.Fatal("测试监听必须指定 IPv4 回环地址")
	}
	settings.ListenAddress = address
	content, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "settings.json"), content, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckStopped缺失损坏和非数值地址失败关闭(t *testing.T) {
	settings := testSettings(t)
	settings.ListenAddress = "synthetic.invalid:18443"
	content, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range [][]byte{nil, []byte(`{}`), []byte(`invalid`), content} {
		directory := t.TempDir()
		if value != nil {
			if err := os.WriteFile(filepath.Join(directory, "settings.json"), value, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if CheckStopped(directory) == nil {
			t.Fatal("缺失、损坏或含 DNS 名称的配置通过核验")
		}
	}
}
