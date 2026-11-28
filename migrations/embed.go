// Package migrations 内嵌全部 SQL 迁移脚本，使 cmd/migrate 编译为不依赖工作目录的单二进制。
package migrations

import "embed"

// FS 包含全部 *.up.sql 与 *.down.sql 迁移脚本。
//
//go:embed *.sql
var FS embed.FS
