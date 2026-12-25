// Package ldp 仅嵌入独立新库系列，避免混入历史迁移。
package ldp

import "embed"

//go:embed *.sql
var Files embed.FS
