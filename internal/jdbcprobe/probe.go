// Package jdbcprobe 提供 Agent 使用的固定 JDBC 连接探针适配。
// 它不接受任意 SQL、JDBC URL、驱动、Java 主类或命令文本，只能启动受控探针验证 ODP 连接及固定预检查。
package jdbcprobe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"ob-data-orch/internal/catalogresult"
	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/exportobject"
	"ob-data-orch/internal/precheckcontract"
	"ob-data-orch/internal/servicelog"
)

const (
	probeMainClass = "com.obdataorch.jdbcprobe.ConnectionProbe"
	probeTimeout   = 10 * time.Second
	maxOutputBytes = 4 * 1024

	connectionProtocolVersion     = 1
	preflightProtocolVersion      = 3
	catalogProtocolVersion        = 4
	batchPreflightProtocolVersion = 5
)

var (
	ErrInvalidRuntime    = errors.New("JDBC 探针运行时无效")
	ErrInvalidRequest    = errors.New("JDBC 探针请求无效")
	ErrProbeFailed       = errors.New("JDBC 探针执行失败")
	ErrConnectionFailed  = errors.New("JDBC 数据库连接失败")
	ErrDriverUnavailable = errors.New("JDBC 驱动不可用")
)

var (
	digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
	hostPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
)

// Runtime 是固定 JDBC 探针运行所需的已核验文件与显式环境。
// 三个文件都必须使用绝对路径和 SHA-256 摘要，防止调用方替换 Java、探针或 Connector/J。
type Runtime struct {
	JavaPath        string
	JavaSHA256      string
	ProbePath       string
	ProbeSHA256     string
	ConnectorPath   string
	ConnectorSHA256 string
	Environment     []string
}

// Request 是一次数据源基础连接测试所需的短时输入。
// Username 和 Password 只在编码到子进程标准输入期间驻留；调用方负责在适当边界清零其原始缓冲区。
type Request struct {
	Host     string
	Port     int
	Username []byte
	Password []byte
}

// PreflightRequest 是固定 EXPORT_PREFLIGHT 的 JDBC 输入。
// CompatibilityMode、Database 和 Table 只用于受控 JDBC 元数据与探针内部固定零行读取，不出现在 argv、环境变量或错误正文。
type PreflightRequest struct {
	Connection        Request
	CompatibilityMode CompatibilityMode
	Database          string
	Table             string
}

// PreflightObject 是冻结的单个导出对象，类型限定为五类已开放对象。
type PreflightObject struct {
	Type string
	Name string
}

// BatchPreflightRequest 在一次固定 JDBC 连接中核对全部冻结对象。
type BatchPreflightRequest struct {
	Connection        Request
	CompatibilityMode CompatibilityMode
	Database          string
	Objects           []PreflightObject
	// 选择条件只用于固定元数据核对，绝不进入用户 SQL 或进程参数。
	IncludeColumnNames []string
	ExcludeColumnNames []string
	Partitions         []string
}

// HasSelection 表示本请求是否需要固定列与分区元数据核对。
func (r BatchPreflightRequest) HasSelection() bool {
	return len(r.IncludeColumnNames) > 0 || len(r.ExcludeColumnNames) > 0 || len(r.Partitions) > 0
}

// CatalogRequest 只允许列举有界数据库名，或指定数据库内的五类已开放对象名。
type CatalogRequest struct {
	Connection        Request
	CompatibilityMode CompatibilityMode
	Database          string
	ObjectType        string
	Keyword           string
}

// CatalogResult 保存完整对象目录；仅数据库目录保留 100 项上限和截断标志。
type CatalogResult struct {
	Objects   []string
	Truncated bool
	Groups    []catalogresult.Group
}

// CompatibilityMode 是已冻结数据源的 OceanBase 兼容模式。
// 它只决定固定元数据 API 的命名空间参数和零行读取中的标识符引用方式，不能由 Agent 本地配置覆盖。
type CompatibilityMode string

const (
	CompatibilityModeMySQL  CompatibilityMode = "MYSQL"
	CompatibilityModeOracle CompatibilityMode = "ORACLE"
)

// ObjectAccess 是固定对象元数据与零行读取的安全投影。
// 它不包含对象名称、SQL、驱动异常或权限细节。
type ObjectAccess string

const (
	ObjectAccessible    ObjectAccess = "ACCESSIBLE"
	ObjectUnavailable   ObjectAccess = "UNAVAILABLE"
	ObjectNotAccessible ObjectAccess = "NOT_ACCESSIBLE"
)

// PreflightResult 同时保存一条 JDBC 连接和固定对象读取检查的安全结论。
type PreflightResult struct {
	Connection   Result
	ObjectAccess ObjectAccess
}

// Result 是可安全写入预检查结果的基础 JDBC 元信息。
// 它不包含地址、用户名、密码、JDBC URL、异常文本或数据库对象信息。
type Result struct {
	ProductName    string
	ProductVersion string
	DriverName     string
	DriverVersion  string
}

type probeResponse struct {
	Status         string                `json:"status"`
	Code           string                `json:"code"`
	ProductName    string                `json:"productName"`
	ProductVersion string                `json:"productVersion"`
	DriverName     string                `json:"driverName"`
	DriverVersion  string                `json:"driverVersion"`
	ObjectAccess   string                `json:"objectAccess"`
	Objects        []string              `json:"objects"`
	Truncated      *bool                 `json:"truncated"`
	Groups         []catalogresult.Group `json:"groups"`
}

// ListObjectsInWorkspace 安装已核验探针后执行一次固定元数据查询。
func ListObjectsInWorkspace(ctx context.Context, workspace credential.Workspace, runtime Runtime, request CatalogRequest) (CatalogResult, error) {
	probePath, probeDigest, err := Install(workspace)
	if err != nil {
		return CatalogResult{}, err
	}
	runtime.ProbePath, runtime.ProbeSHA256 = probePath, probeDigest
	return ListObjects(ctx, runtime, request)
}

// ListObjects 使用探针协议 v4；请求和响应均受长度约束，不接受 SQL。
func ListObjects(ctx context.Context, runtime Runtime, request CatalogRequest) (CatalogResult, error) {
	if !validRuntime(runtime) {
		return CatalogResult{}, ErrInvalidRuntime
	}
	if !validRequest(request.Connection) || !validCompatibilityMode(request.CompatibilityMode) ||
		!validCatalogRequestScope(request.Database, request.ObjectType) ||
		(exportobject.Supported(request.ObjectType) && !exportobject.ValidForMode(request.ObjectType, string(request.CompatibilityMode))) ||
		len(request.Keyword) > 100 || !utf8.ValidString(request.Keyword) || request.Keyword != strings.TrimSpace(request.Keyword) {
		return CatalogResult{}, ErrInvalidRequest
	}
	for _, character := range request.Keyword {
		if unicode.IsControl(character) {
			return CatalogResult{}, ErrInvalidRequest
		}
	}
	input := encodeProbeRequest(catalogProtocolVersion, request.Connection, [][]byte{[]byte(request.CompatibilityMode), []byte(request.Database), []byte(request.ObjectType), []byte(request.Keyword)})
	defer zero(input)
	maximum := catalogresult.MaxResponseBytes
	if request.ObjectType == "DATABASE" {
		maximum = 64 * 1024
	}
	timeout := probeTimeout
	// 完整表目录也承接纯数据模式原先的批量读取预算。
	if request.ObjectType == "ALL" || request.ObjectType == "TABLE" && request.Keyword == "" {
		timeout = 35 * time.Second
	}
	output, err := runProbeLimitedWithTimeout(ctx, runtime, input, maximum, timeout)
	if err != nil {
		return CatalogResult{}, err
	}
	defer zero(output)
	result, err := parseCatalogResponseForType(output, request.ObjectType)
	if err == nil && request.ObjectType == "ALL" && !catalogresult.ValidGroupsForMode(result.Groups, string(request.CompatibilityMode)) {
		return CatalogResult{}, ErrProbeFailed
	}
	return result, err
}

// validCatalogRequestScope 与控制面冻结条件保持一致，防止探针接收任意元数据范围。
func validCatalogRequestScope(database, objectType string) bool {
	if objectType == "DATABASE" {
		return database == ""
	}
	return (objectType == "ALL" || exportobject.Supported(objectType)) && validObjectIdentifier(database)
}

func parseCatalogResponse(output []byte) (CatalogResult, error) {
	return parseCatalogResponseForType(output, "TABLE")
}

func parseCatalogResponseForType(output []byte, objectType string) (CatalogResult, error) {
	response, err := decodeResponse(output)
	if err != nil {
		return CatalogResult{}, ErrProbeFailed
	}
	if response.Status != "SUCCESS" || response.Code != "" || response.ObjectAccess != "" ||
		response.ProductName != "" || response.ProductVersion != "" || response.DriverName != "" || response.DriverVersion != "" ||
		response.Truncated == nil || (objectType == "DATABASE" && len(response.Objects) > 100) ||
		(objectType != "DATABASE" && *response.Truncated) {
		return CatalogResult{}, ErrProbeFailed
	}
	if objectType == "ALL" {
		if response.Objects == nil || len(response.Objects) != 0 || *response.Truncated || !catalogresult.ValidGroups(response.Groups) {
			return CatalogResult{}, ErrProbeFailed
		}
		return CatalogResult{Groups: response.Groups}, nil
	}
	if response.Objects == nil || len(response.Groups) != 0 {
		return CatalogResult{}, ErrProbeFailed
	}
	seen := map[string]bool{}
	for _, name := range response.Objects {
		if !validObjectIdentifier(name) || strings.ContainsAny(name, "*,") || seen[name] {
			return CatalogResult{}, ErrProbeFailed
		}
		seen[name] = true
	}
	return CatalogResult{Objects: response.Objects, Truncated: *response.Truncated}, nil
}

// TestConnection 直接启动固定 Java 主类，完成 ODP 基础 JDBC 连接测试。
// 它不向 argv 或环境变量写入连接输入；标准错误只被排空以防止子进程阻塞，绝不作为错误正文返回。
func TestConnection(ctx context.Context, runtime Runtime, request Request) (Result, error) {
	if !validRuntime(runtime) {
		return Result{}, ErrInvalidRuntime
	}
	if !validRequest(request) {
		return Result{}, ErrInvalidRequest
	}
	input := encodeRequest(request)
	defer zero(input)
	output, err := runProbe(ctx, runtime, input)
	if err != nil {
		return Result{}, err
	}
	defer zero(output)
	return parseResponse(output)
}

// TestBatchPreflight 使用一次受控子进程和 JDBC 连接逐项核对冻结对象，仅返回汇总三态。
func TestBatchPreflight(ctx context.Context, runtime Runtime, request BatchPreflightRequest) (PreflightResult, error) {
	if !validRuntime(runtime) {
		return PreflightResult{}, ErrInvalidRuntime
	}
	if !validBatchPreflightRequest(request) {
		return PreflightResult{}, ErrInvalidRequest
	}
	input := encodeBatchPreflightRequest(request)
	defer zero(input)
	output, err := runProbeLimitedWithTimeout(ctx, runtime, input, maxOutputBytes, 90*time.Second)
	if err != nil {
		return PreflightResult{}, err
	}
	defer zero(output)
	return parsePreflightResponse(output)
}

func validBatchPreflightRequest(request BatchPreflightRequest) bool {
	if !validSelection(request) {
		return false
	}
	if !validRequest(request.Connection) || !validCompatibilityMode(request.CompatibilityMode) || !validObjectIdentifier(request.Database) || len(request.Objects) == 0 {
		return false
	}
	for _, object := range request.Objects {
		if !validObjectIdentifier(object.Name) || strings.ContainsAny(object.Name, "*,") {
			return false
		}
		if !exportobject.ValidForMode(object.Type, string(request.CompatibilityMode)) {
			return false
		}
	}
	return true
}

func validSelection(request BatchPreflightRequest) bool {
	return precheckcontract.ValidSelectionIdentifiers(request.IncludeColumnNames) && precheckcontract.ValidSelectionIdentifiers(request.ExcludeColumnNames) && precheckcontract.ValidSelectionIdentifiers(request.Partitions)
}

func encodeBatchPreflightRequest(request BatchPreflightRequest) []byte {
	length := 4 + 4 + len(request.Connection.Host) + 4 + 4 + len(request.Connection.Username) + 4 + len(request.Connection.Password) + 4 + len(request.CompatibilityMode) + 4 + len(request.Database) + 4
	for _, object := range request.Objects {
		length += 4 + len(object.Type) + 4 + len(object.Name)
	}
	if request.HasSelection() {
		for _, list := range [][]string{request.IncludeColumnNames, request.ExcludeColumnNames, request.Partitions} {
			length += 4
			for _, value := range list {
				length += 4 + len(value)
			}
		}
	}
	result := make([]byte, length)
	offset := 0
	writeInt := func(value int) {
		binary.BigEndian.PutUint32(result[offset:offset+4], uint32(value))
		offset += 4
	}
	writeBytes := func(value []byte) {
		writeInt(len(value))
		copy(result[offset:], value)
		offset += len(value)
	}
	version := batchPreflightProtocolVersion
	if request.HasSelection() {
		version = 7
	}
	writeInt(version)
	writeBytes([]byte(request.Connection.Host))
	writeInt(request.Connection.Port)
	writeBytes(request.Connection.Username)
	writeBytes(request.Connection.Password)
	writeBytes([]byte(request.CompatibilityMode))
	writeBytes([]byte(request.Database))
	writeInt(len(request.Objects))
	for _, object := range request.Objects {
		writeBytes([]byte(object.Type))
		writeBytes([]byte(object.Name))
	}
	if request.HasSelection() {
		for _, list := range [][]string{request.IncludeColumnNames, request.ExcludeColumnNames, request.Partitions} {
			writeInt(len(list))
			for _, value := range list {
				writeBytes([]byte(value))
			}
		}
	}
	return result
}

func runProbe(ctx context.Context, runtime Runtime, input []byte) ([]byte, error) {
	return runProbeLimited(ctx, runtime, input, maxOutputBytes)
}

func runProbeLimited(ctx context.Context, runtime Runtime, input []byte, maximum int) ([]byte, error) {
	return runProbeLimitedWithTimeout(ctx, runtime, input, maximum, probeTimeout)
}

// runProbeLimitedWithTimeout 按请求范围限制单次固定探针时限。
func runProbeLimitedWithTimeout(ctx context.Context, runtime Runtime, input []byte, maximum int, timeout time.Duration) ([]byte, error) {
	return runFixedProbe(ctx, runtime, input, maximum, timeout, probeMainClass)
}

// runFixedProbe 只接受仓库内三个固定探针主类，调用方不能提供任意入口或 Shell。
func runFixedProbe(ctx context.Context, runtime Runtime, input []byte, maximum int, timeout time.Duration, mainClass string) ([]byte, error) {
	if mainClass != probeMainClass && mainClass != normalImportMainClass && mainClass != directLoadMainClass {
		return nil, ErrInvalidRequest
	}
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	arguments := []string{"-cp", runtime.ProbePath + string(os.PathListSeparator) + runtime.ConnectorPath, mainClass}
	command := exec.CommandContext(bounded, runtime.JavaPath, arguments...)
	command.Dir = filepath.Dir(runtime.ProbePath)
	command.Env = append([]string(nil), runtime.Environment...)
	stdin, err := command.StdinPipe()
	if err != nil {
		recordProbeDiagnostic(ctx, "stdin_pipe", "")
		return nil, ErrProbeFailed
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		recordProbeDiagnostic(ctx, "stdout_pipe", "")
		return nil, ErrProbeFailed
	}
	stderr, err := command.StderrPipe()
	if err != nil {
		recordProbeDiagnostic(ctx, "stderr_pipe", "")
		return nil, ErrProbeFailed
	}
	if err := command.Start(); err != nil {
		recordProbeDiagnostic(ctx, "process_start", "")
		return nil, ErrProbeFailed
	}
	writeDone := make(chan error, 1)
	go func() {
		_, writeErr := stdin.Write(input)
		closeErr := stdin.Close()
		if writeErr != nil || closeErr != nil {
			writeDone <- ErrProbeFailed
			return
		}
		writeDone <- nil
	}()
	var group sync.WaitGroup
	group.Add(2)
	var output []byte
	var outputErr error
	go func() {
		defer group.Done()
		output, outputErr = readLimited(stdout, maximum)
	}()
	go func() {
		defer group.Done()
		_, _ = io.Copy(io.Discard, stderr)
	}()
	group.Wait()
	written := <-writeDone
	waitErr := command.Wait()
	if written != nil || outputErr != nil {
		phase := "stdin_write"
		if outputErr != nil {
			phase = "stdout_read"
		}
		recordProbeDiagnostic(ctx, phase, "")
		zero(output)
		return nil, ErrProbeFailed
	}
	if waitErr != nil {
		_, responseErr := parseResponse(output)
		if errors.Is(responseErr, ErrConnectionFailed) || errors.Is(responseErr, ErrDriverUnavailable) || errors.Is(responseErr, ErrInvalidRequest) {
			zero(output)
			return nil, responseErr
		}
		phase := "process_exit"
		if bounded.Err() != nil {
			phase = "process_timeout"
		} else if response, decodeErr := decodeResponse(output); decodeErr == nil && response.Status == "SUCCESS" {
			phase = "process_exit_after_success"
		}
		recordProbeDiagnostic(ctx, phase, "")
		zero(output)
		return nil, ErrProbeFailed
	}
	return output, nil
}

func recordProbeDiagnostic(ctx context.Context, stage, category string) {
	// 细分探针内部阶段供调试；调用层负责记录检查结果。
	reason := jdbcProbeStages[stage]
	if detail := jdbcProbeResponseReasons[category]; detail != "" {
		reason += "，" + detail
	}
	servicelog.Event(ctx, slog.LevelDebug, "jdbc_probe", "jdbc.probe_failed", reason,
		slog.String("stage", stage), slog.String("category", category), slog.String("error_code", "JDBC_PROBE_"+strings.ToUpper(stage)+"_FAILED"))
}

var jdbcProbeStages = map[string]string{
	"asset_install":              "固定 JDBC 探针文件未能安装到私有工作区",
	"runtime_validation":         "固定 JDBC 探针的 Java、驱动或隔离环境未通过核验",
	"request_validation":         "固定 JDBC 探针请求字段未通过校验",
	"response_validation":        "固定 JDBC 探针回执未通过校验",
	"stdin_pipe":                 "无法创建固定 JDBC 探针的输入管道",
	"stdout_pipe":                "无法创建固定 JDBC 探针的输出管道",
	"stderr_pipe":                "无法创建固定 JDBC 探针的错误输出管道",
	"process_start":              "系统未能启动固定 JDBC 探针进程",
	"stdin_write":                "固定 JDBC 探针输入未完整写入",
	"stdout_read":                "固定 JDBC 探针输出未完整读取",
	"process_exit":               "固定 JDBC 探针进程异常退出",
	"process_timeout":            "固定 JDBC 探针在执行时限内未退出",
	"process_exit_after_success": "固定 JDBC 探针返回成功标记，但进程异常退出，未确认成功",
}

var jdbcProbeResponseReasons = map[string]string{
	"connection_failed":  "探针未能建立数据库会话",
	"driver_unavailable": "探针未能加载固定驱动",
	"invalid_request":    "探针拒绝请求字段",
	"invalid_response":   "探针响应格式或状态不符合协议",
}

func validRuntime(runtime Runtime) bool {
	if len(runtime.Environment) == 0 || forbiddenEnvironment(runtime.Environment) {
		return false
	}
	for _, file := range []struct {
		path   string
		digest string
	}{
		{runtime.JavaPath, runtime.JavaSHA256},
		{runtime.ProbePath, runtime.ProbeSHA256},
		{runtime.ConnectorPath, runtime.ConnectorSHA256},
	} {
		if !absoluteRegularFile(file.path) || !digestMatches(file.path, file.digest) {
			return false
		}
	}
	return true
}

func validRequest(request Request) bool {
	return hostPattern.MatchString(request.Host) && request.Port >= 1 && request.Port <= 65535 && len(request.Username) > 0 && len(request.Username) <= 256 && len(request.Password) > 0 && len(request.Password) <= 4096 && !bytes.ContainsAny(request.Username, "\r\n") && !bytes.ContainsAny(request.Password, "\r\n")
}

func validPreflightRequest(request PreflightRequest) bool {
	return validRequest(request.Connection) && validCompatibilityMode(request.CompatibilityMode) && validObjectIdentifier(request.Database) && validObjectIdentifier(request.Table)
}

func validCompatibilityMode(mode CompatibilityMode) bool {
	return mode == CompatibilityModeMySQL || mode == CompatibilityModeOracle
}

func validObjectIdentifier(value string) bool {
	if value == "" || len(value) > 256 || value != strings.TrimSpace(value) || !utf8.ValidString(value) || strings.ContainsAny(value, "\x00\r\n") {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

func encodeRequest(request Request) []byte {
	return encodeProbeRequest(connectionProtocolVersion, request, nil)
}

func encodePreflightRequest(request PreflightRequest) []byte {
	return encodeProbeRequest(preflightProtocolVersion, request.Connection, [][]byte{[]byte(request.CompatibilityMode), []byte(request.Database), []byte(request.Table)})
}

func encodeProbeRequest(version int, request Request, fields [][]byte) []byte {
	length := 4 + 4 + len(request.Host) + 4 + 4 + len(request.Username) + 4 + len(request.Password)
	for _, field := range fields {
		length += 4 + len(field)
	}
	result := make([]byte, length)
	offset := 0
	writeInt := func(value int) {
		binary.BigEndian.PutUint32(result[offset:offset+4], uint32(value))
		offset += 4
	}
	writeBytes := func(value []byte) {
		writeInt(len(value))
		copy(result[offset:], value)
		offset += len(value)
	}
	writeInt(version)
	writeBytes([]byte(request.Host))
	writeInt(request.Port)
	writeBytes(request.Username)
	writeBytes(request.Password)
	for _, field := range fields {
		writeBytes(field)
	}
	return result
}

func readLimited(reader io.Reader, maximum int) ([]byte, error) {
	if maximum < 1 {
		return nil, ErrProbeFailed
	}
	buffer := make([]byte, 1024)
	defer zero(buffer)
	// 小目录不预分配整个资源预算，缓冲区随实际响应增长。
	result := make([]byte, 0, min(maximum, 4096))
	for {
		count, err := reader.Read(buffer)
		if count > 0 {
			if len(result)+count > maximum {
				zero(result)
				for err == nil {
					_, err = reader.Read(buffer)
				}
				return nil, ErrProbeFailed
			}
			result = append(result, buffer[:count]...)
			zero(buffer[:count])
		}
		if errors.Is(err, io.EOF) {
			return result, nil
		}
		if err != nil {
			zero(result)
			return nil, ErrProbeFailed
		}
	}
}

func parseResponse(output []byte) (Result, error) {
	response, err := decodeResponse(output)
	if err != nil || response.ObjectAccess != "" || response.Objects != nil || response.Truncated != nil || response.Groups != nil {
		return Result{}, ErrProbeFailed
	}
	return parseConnectionResponse(response)
}

func parsePreflightResponse(output []byte) (PreflightResult, error) {
	response, err := decodeResponse(output)
	if err != nil {
		return PreflightResult{}, ErrProbeFailed
	}
	if response.Objects != nil || response.Truncated != nil || response.Groups != nil {
		return PreflightResult{}, ErrProbeFailed
	}
	connection, err := parseConnectionResponse(response)
	if err != nil {
		return PreflightResult{}, err
	}
	objectAccess := ObjectAccess(response.ObjectAccess)
	if objectAccess != ObjectAccessible && objectAccess != ObjectUnavailable && objectAccess != ObjectNotAccessible {
		return PreflightResult{}, ErrProbeFailed
	}
	return PreflightResult{Connection: connection, ObjectAccess: objectAccess}, nil
}

func decodeResponse(output []byte) (probeResponse, error) {
	var response probeResponse
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&response); err != nil {
		return probeResponse{}, err
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return probeResponse{}, errors.New("JDBC 探针响应包含额外内容")
	}
	return response, nil
}

func parseConnectionResponse(response probeResponse) (Result, error) {
	if response.Status == "FAILED" && response.ProductName == "" && response.ProductVersion == "" && response.DriverName == "" && response.DriverVersion == "" {
		switch response.Code {
		case "CONNECTION_FAILED":
			return Result{}, ErrConnectionFailed
		case "DRIVER_UNAVAILABLE":
			return Result{}, ErrDriverUnavailable
		case "INVALID_INPUT":
			return Result{}, ErrInvalidRequest
		default:
			return Result{}, ErrProbeFailed
		}
	}
	if response.Status != "SUCCESS" || response.Code != "" || !safeMetadata(response.ProductName) || !safeMetadata(response.ProductVersion) || !safeMetadata(response.DriverName) || !safeMetadata(response.DriverVersion) {
		return Result{}, ErrProbeFailed
	}
	return Result{ProductName: response.ProductName, ProductVersion: response.ProductVersion, DriverName: response.DriverName, DriverVersion: response.DriverVersion}, nil
}

func safeMetadata(value string) bool {
	return len(value) <= 256 && !strings.ContainsAny(value, "\r\n\x00")
}

func absoluteRegularFile(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func digestMatches(path, expected string) bool {
	if !digestPattern.MatchString(expected) {
		return false
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	defer zero(content)
	digest := sha256.Sum256(content)
	return strings.EqualFold(hex.EncodeToString(digest[:]), expected)
}

func forbiddenEnvironment(environment []string) bool {
	seen := make(map[string]struct{}, len(environment))
	for _, item := range environment {
		key, _, found := strings.Cut(item, "=")
		if !found || key == "" || strings.ContainsRune(item, 0) {
			return true
		}
		key = strings.ToUpper(key)
		if _, exists := seen[key]; exists || key == "JAVA_OPTS" || key == "JAVA_TOOL_OPTIONS" || key == "JDK_JAVA_OPTIONS" || key == "_JAVA_OPTIONS" || key == "CLASSPATH" || key == "LD_PRELOAD" {
			return true
		}
		seen[key] = struct{}{}
	}
	return false
}

func zero(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
