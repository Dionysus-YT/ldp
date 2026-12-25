package jdbcprobe

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"ldp/internal/credential"
)

func Test连接探针请求使用网络字节序且不含额外字段(t *testing.T) {
	request := Request{Host: "127.0.0.1", Port: 2883, Username: []byte("synthetic-user"), Password: []byte("synthetic-password")}
	encoded := encodeRequest(request)
	defer zero(encoded)
	readInt := func(offset int) int { return int(binary.BigEndian.Uint32(encoded[offset : offset+4])) }
	if readInt(0) != 1 || readInt(4) != len(request.Host) {
		t.Fatalf("请求头不是网络字节序: %v", encoded[:8])
	}
	if !bytes.Contains(encoded, request.Password) || !bytes.Contains(encoded, request.Username) {
		t.Fatal("请求没有保留短时标准输入字段")
	}
}

func Test连接探针只释放到预检查私有运行目录(t *testing.T) {
	workspace, err := credential.CreateWorkspace(t.TempDir(), "precheck-1")
	if err != nil {
		t.Fatalf("CreateWorkspace() 错误 = %v", err)
	}
	t.Cleanup(func() { _ = workspace.Cleanup() })
	path, digest, err := Install(workspace)
	if err != nil {
		t.Fatalf("Install() 错误 = %v", err)
	}
	if filepath.Dir(path) != workspace.RuntimeDirectory() || len(digest) != 64 {
		t.Fatalf("探针位置或摘要错误: %q, %q", path, digest)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取探针错误 = %v", err)
	}
	defer zero(content)
	if got := sha256Digest(content); got != digest {
		t.Fatalf("探针摘要 = %q，期望 %q", got, digest)
	}
	if _, _, err := Install(workspace); !errors.Is(err, ErrProbeFailed) {
		t.Fatalf("重复释放错误 = %v", err)
	}
}

func sha256Digest(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

func Test连接探针拒绝不安全运行时和请求(t *testing.T) {
	if validRequest(Request{Host: "host;unsafe", Port: 2883, Username: []byte("user"), Password: []byte("password")}) {
		t.Fatal("不安全主机被接受")
	}
	if validRequest(Request{Host: "odp.example", Port: 2883, Username: []byte("user"), Password: []byte("password\nunsafe")}) {
		t.Fatal("换行密码被接受")
	}
	if validRuntime(Runtime{Environment: []string{"PATH=C:\\Windows", "JAVA_TOOL_OPTIONS=-Dunsafe=true"}}) {
		t.Fatal("注入环境被接受")
	}
	if _, err := parseResponse([]byte(`{"status":"FAILED","code":"CONNECTION_FAILED"}`)); !errors.Is(err, ErrConnectionFailed) {
		t.Fatalf("失败响应错误 = %v", err)
	}
}

func Test连接探针失败只接受固定安全状态码(t *testing.T) {
	for _, test := range []struct {
		body string
		want error
	}{
		{body: `{"status":"FAILED","code":"DRIVER_UNAVAILABLE"}`, want: ErrDriverUnavailable},
		{body: `{"status":"FAILED","code":"INVALID_INPUT"}`, want: ErrInvalidRequest},
		{body: `{"status":"FAILED","code":"UNSAFE_DETAIL"}`, want: ErrProbeFailed},
		{body: `{"status":"FAILED","code":"CONNECTION_FAILED","driverName":"leak"}`, want: ErrProbeFailed},
	} {
		if _, err := parseResponse([]byte(test.body)); !errors.Is(err, test.want) {
			t.Fatalf("响应 %s 错误 = %v，期望 %v", test.body, err, test.want)
		}
	}
}

func Test连接探针只接受完整安全成功响应(t *testing.T) {
	result, err := parseResponse([]byte(`{"status":"SUCCESS","productName":"OceanBase","productVersion":"4.3","driverName":"OceanBase Connector/J","driverVersion":"2.4.14"}`))
	if err != nil || result.DriverVersion != "2.4.14" {
		t.Fatalf("parseResponse() = %#v, %v", result, err)
	}
	if _, err := parseResponse([]byte(`{"status":"SUCCESS","productName":"unsafe\nvalue","productVersion":"4.3","driverName":"driver","driverVersion":"2"}`)); !errors.Is(err, ErrProbeFailed) {
		t.Fatalf("换行元信息错误 = %v", err)
	}
}

func Test预检查请求使用固定V3帧且拒绝不安全对象标识(t *testing.T) {
	request := PreflightRequest{
		Connection:        Request{Host: "127.0.0.1", Port: 2883, Username: []byte("synthetic-user"), Password: []byte("synthetic-password")},
		CompatibilityMode: CompatibilityModeMySQL,
		Database:          "synthetic_db",
		Table:             "synthetic_table",
	}
	encoded := encodePreflightRequest(request)
	defer zero(encoded)
	if version := int(binary.BigEndian.Uint32(encoded[:4])); version != preflightProtocolVersion || !bytes.Contains(encoded, []byte(request.CompatibilityMode)) || !bytes.Contains(encoded, []byte(request.Database)) || !bytes.Contains(encoded, []byte(request.Table)) {
		t.Fatalf("预检查请求未使用固定 v3 帧: %v", encoded)
	}
	for _, invalid := range []PreflightRequest{
		{Connection: request.Connection, CompatibilityMode: CompatibilityModeMySQL, Database: "", Table: request.Table},
		{Connection: request.Connection, CompatibilityMode: CompatibilityModeMySQL, Database: " database", Table: request.Table},
		{Connection: request.Connection, CompatibilityMode: CompatibilityModeMySQL, Database: request.Database, Table: "unsafe\nname"},
		{Connection: request.Connection, CompatibilityMode: CompatibilityModeMySQL, Database: request.Database, Table: string([]byte{0xff})},
		{Connection: request.Connection, CompatibilityMode: "UNKNOWN", Database: request.Database, Table: request.Table},
	} {
		if validPreflightRequest(invalid) {
			t.Fatalf("不安全预检查对象被接受: %#v", invalid)
		}
	}
}

func Test预检查响应只接受固定对象安全投影(t *testing.T) {
	for _, access := range []ObjectAccess{ObjectAccessible, ObjectNotAccessible, ObjectUnavailable} {
		body := []byte(`{"status":"SUCCESS","productName":"OceanBase","productVersion":"4.3","driverName":"OceanBase Connector/J","driverVersion":"2.4.14","objectAccess":"` + string(access) + `"}`)
		result, err := parsePreflightResponse(body)
		if err != nil || result.ObjectAccess != access || result.Connection.DriverVersion != "2.4.14" {
			t.Fatalf("parsePreflightResponse(%q) = %#v, %v", access, result, err)
		}
	}
	body := []byte(`{"status":"SUCCESS","productName":"OceanBase","productVersion":"4.3","driverName":"OceanBase Connector/J","driverVersion":"2.4.14","objectAccess":"ACCESSIBLE"}`)
	for _, invalid := range []string{"", "LEAKED_OBJECT", "ACCESSIBLE\nunsafe"} {
		invalidBody := []byte(`{"status":"SUCCESS","productName":"OceanBase","productVersion":"4.3","driverName":"OceanBase Connector/J","driverVersion":"2.4.14","objectAccess":"` + invalid + `"}`)
		if _, err := parsePreflightResponse(invalidBody); !errors.Is(err, ErrProbeFailed) {
			t.Fatalf("对象响应 %q 错误 = %v", invalid, err)
		}
	}
	if _, err := parseResponse(body); !errors.Is(err, ErrProbeFailed) {
		t.Fatalf("v1 解析器接受了 v2 对象响应: %v", err)
	}
	if _, err := parsePreflightResponse([]byte(`{"status":"SUCCESS","objectAccess":"ACCESSIBLE","groups":[]}`)); !errors.Is(err, ErrProbeFailed) {
		t.Fatalf("预检查解析器接受了目录响应字段: %v", err)
	}
}

func Test批量预检查V5帧包含全部冻结对象且拒绝非法分类(t *testing.T) {
	request := BatchPreflightRequest{
		Connection:        Request{Host: "synthetic.example", Port: 2883, Username: []byte("user"), Password: []byte("password")},
		CompatibilityMode: CompatibilityModeMySQL, Database: "synthetic_db",
		Objects: []PreflightObject{{Type: "TABLE", Name: "table_one"}, {Type: "VIEW", Name: "view_one"}, {Type: "SEQUENCE", Name: "seq_one"}},
	}
	if !validBatchPreflightRequest(request) {
		t.Fatal("有效的五类冻结对象请求被拒绝")
	}
	encoded := encodeBatchPreflightRequest(request)
	defer zero(encoded)
	reader := bytes.NewReader(encoded)
	readInt := func() int {
		var value uint32
		if err := binary.Read(reader, binary.BigEndian, &value); err != nil {
			t.Fatal(err)
		}
		return int(value)
	}
	readBytes := func() string {
		length := readInt()
		value := make([]byte, length)
		if _, err := reader.Read(value); err != nil {
			t.Fatal(err)
		}
		return string(value)
	}
	if readInt() != batchPreflightProtocolVersion || readBytes() != request.Connection.Host || readInt() != request.Connection.Port || readBytes() != "user" || readBytes() != "password" || readBytes() != "MYSQL" || readBytes() != request.Database || readInt() != len(request.Objects) {
		t.Fatal("批量预检查固定帧头不匹配")
	}
	for _, object := range request.Objects {
		if readBytes() != object.Type || readBytes() != object.Name {
			t.Fatal("批量预检查冻结对象顺序或分类不匹配")
		}
	}
	if reader.Len() != 0 {
		t.Fatal("批量预检查请求包含额外字段")
	}
	for _, invalid := range []PreflightObject{{Type: "TRIGGER", Name: "synthetic"}, {Type: "TABLE", Name: "bad,name"}, {Type: "TABLE", Name: "bad\nname"}} {
		request.Objects = []PreflightObject{invalid}
		if validBatchPreflightRequest(request) {
			t.Fatalf("非法冻结对象被接受：%#v", invalid)
		}
	}
}

func Test导出对象目录响应必须有界且完整(t *testing.T) {
	result, err := parseCatalogResponse([]byte(`{"status":"SUCCESS","objects":["orders","users"],"truncated":false}`))
	if err != nil || len(result.Objects) != 2 || result.Truncated {
		t.Fatalf("目录响应 = %#v, %v", result, err)
	}
	for _, body := range []string{
		`{"status":"SUCCESS","objects":["orders"]}`,
		`{"status":"SUCCESS","truncated":false}`,
		`{"status":"SUCCESS","objects":["orders","orders"],"truncated":false}`,
		`{"status":"SUCCESS","objects":["unsafe,name"],"truncated":false}`,
		`{"status":"SUCCESS","objects":[],"truncated":false,"productName":"leaked"}`,
	} {
		if _, err := parseCatalogResponse([]byte(body)); !errors.Is(err, ErrProbeFailed) {
			t.Fatalf("非法目录响应 %q 得到 %v", body, err)
		}
	}
}

func Test批量目录响应按五类验证(t *testing.T) {
	body := []byte(`{"status":"SUCCESS","objects":[],"truncated":false,"groups":[{"objectType":"TABLE","objects":["orders"],"truncated":false,"unavailable":false},{"objectType":"VIEW","objects":[],"truncated":false,"unavailable":false},{"objectType":"FUNCTION","objects":[],"truncated":false,"unavailable":true},{"objectType":"PROCEDURE","objects":[],"truncated":false,"unavailable":false},{"objectType":"SEQUENCE","objects":["seq_id"],"truncated":false,"unavailable":false}]}`)
	result, err := parseCatalogResponseForType(body, "ALL")
	if err != nil || len(result.Groups) != 5 || result.Groups[4].Objects[0] != "seq_id" {
		t.Fatalf("批量目录解析失败：%#v, %v", result, err)
	}
	if _, err := parseCatalogResponseForType(body, "TABLE"); !errors.Is(err, ErrProbeFailed) {
		t.Fatalf("单类查询接受批量目录：%v", err)
	}
}

func Test数据库目录探针范围失败关闭(t *testing.T) {
	for _, test := range []struct {
		database   string
		objectType string
		valid      bool
	}{
		{"", "DATABASE", true},
		{"synthetic_db", "DATABASE", false},
		{"synthetic_db", "TABLE", true},
		{"", "TABLE", false},
		{"", "SCHEMA", false},
	} {
		if got := validCatalogRequestScope(test.database, test.objectType); got != test.valid {
			t.Fatalf("目录范围 %q/%q = %v", test.database, test.objectType, got)
		}
	}
}
