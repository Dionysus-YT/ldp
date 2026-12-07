package exportdomain

import (
	"testing"

	"ob-data-orch/internal/store"
)

// TestCsvNoneRequiresExplicitEscape 验证 NONE 模式在进入工具前满足官方序列化依赖。
func TestCsvNoneRequiresExplicitEscape(t *testing.T) {
	if validateCsvOptions(store.CsvOptions{ColumnQuoteMode: "none"}) == nil {
		t.Fatal("缺少转义字符的 NONE 模式不得进入真实工具")
	}
	if err := validateCsvOptions(store.CsvOptions{ColumnQuoteMode: "none", EscapeCharacter: "\\"}); err != nil {
		t.Fatal("合法 NONE 模式应接受显式单字节转义字符")
	}
}
