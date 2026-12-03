package httpx

import (
	"bytes"
	"encoding/json"
)

// PatchField 表示 JSON PATCH 请求中的三态字段：未传（Set=false）、显式 null（Set=true, Null=true）
// 或具体类型值 T（Set=true, Null=false）。UnmarshalJSON 在遇到字段类型不匹配时记录字段级错误而非
// 中断外层严格解码，使调用方按字段返回精准错误码；值字段不导出，强制经 Value() 安全读取。
type PatchField[T any] struct {
	Set  bool
	Null bool
	val  T
	err  error
}

// UnmarshalJSON 记录字段已传入，并在显式 null、合法值 T 与类型不匹配之间分流。
func (f *PatchField[T]) UnmarshalJSON(data []byte) error {
	f.Set = true
	f.err = nil
	var zero T
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		f.Null = true
		f.val = zero
		return nil
	}
	f.Null = false
	var v T
	if f.err = json.Unmarshal(data, &v); f.err == nil {
		f.val = v
	} else {
		f.val = zero
	}
	return nil
}

// Value 在字段已传、非 null 且类型匹配时返回解码值与 true；否则返回零值与 false。
func (f PatchField[T]) Value() (T, bool) {
	if !f.Set || f.Null || f.err != nil {
		var zero T
		return zero, false
	}
	return f.val, true
}

// Err 返回字段值反序列化为 T 时的类型错误（字段未传或显式 null 时为 nil）。
func (f PatchField[T]) Err() error { return f.err }
