package redirector

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"ori/internal/analytics/click"
)

// buildTestCountryMMDB 生成最小合法 MaxMind DB v2（IPv4, 24-bit 记录）测试库：
//   - 0.0.0.0/1     -> country.iso_code = "AU"（同时满足 OpenCountryMMDB 对 1.1.1.1 的探测）
//   - 128.0.0.0/2   -> country.iso_code = "US"
//   - 192.0.0.0/3   -> registered_country.iso_code = "GB"
//   - 224.0.0.0/3   -> 未命中
func buildTestCountryMMDB(t *testing.T) string {
	t.Helper()

	var data bytes.Buffer
	offsetAU := uint(data.Len())
	writeMMDBMap(&data, map[string]map[string]string{
		"country": {"iso_code": "AU"},
	})
	offsetUS := uint(data.Len())
	writeMMDBMap(&data, map[string]map[string]string{
		"country": {"iso_code": "US"},
	})
	offsetGB := uint(data.Len())
	writeMMDBMap(&data, map[string]map[string]string{
		"registered_country": {"iso_code": "GB"},
	})

	const nodeCount = 3
	recValue := func(offset uint) uint32 {
		return uint32(nodeCount + 16 + offset)
	}

	var tree bytes.Buffer
	writeNode24(&tree, recValue(offsetAU), 1)         // node 0: bit0=0 -> AU, bit0=1 -> node 1
	writeNode24(&tree, recValue(offsetUS), 2)         // node 1: bit1=0 -> US, bit1=1 -> node 2
	writeNode24(&tree, recValue(offsetGB), nodeCount) // node 2: bit2=0 -> GB, bit2=1 -> not found

	var meta bytes.Buffer
	writeMMDBMeta(&meta, nodeCount)

	var out bytes.Buffer
	out.Write(tree.Bytes())
	out.Write(make([]byte, 16))
	out.Write(data.Bytes())
	out.WriteString("\xAB\xCD\xEFMaxMind.com")
	out.Write(meta.Bytes())

	path := filepath.Join(t.TempDir(), "test-country.mmdb")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatalf("write test mmdb: %v", err)
	}
	return path
}

func writeNode24(buf *bytes.Buffer, left, right uint32) {
	buf.WriteByte(byte(left >> 16))
	buf.WriteByte(byte(left >> 8))
	buf.WriteByte(byte(left))
	buf.WriteByte(byte(right >> 16))
	buf.WriteByte(byte(right >> 8))
	buf.WriteByte(byte(right))
}

func writeMMDBString(buf *bytes.Buffer, s string) {
	buf.WriteByte(byte((2 << 5) | len(s)))
	buf.WriteString(s)
}

func writeMMDBUint16(buf *bytes.Buffer, v uint16) {
	if v == 0 {
		buf.WriteByte(byte(5 << 5))
		return
	}
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	if b[0] == 0 {
		buf.WriteByte(byte((5 << 5) | 1))
		buf.WriteByte(b[1])
		return
	}
	buf.WriteByte(byte((5 << 5) | 2))
	buf.Write(b[:])
}

func writeMMDBUint32(buf *bytes.Buffer, v uint32) {
	if v == 0 {
		buf.WriteByte(byte(6 << 5))
		return
	}
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	start := 0
	for start < 3 && b[start] == 0 {
		start++
	}
	n := 4 - start
	buf.WriteByte(byte((6 << 5) | n))
	buf.Write(b[start:])
}

func writeMMDBMap(buf *bytes.Buffer, m map[string]map[string]string) {
	buf.WriteByte(byte((7 << 5) | len(m)))
	for k, inner := range m {
		writeMMDBString(buf, k)
		buf.WriteByte(byte((7 << 5) | len(inner)))
		for ik, iv := range inner {
			writeMMDBString(buf, ik)
			writeMMDBString(buf, iv)
		}
	}
}

func writeMMDBMeta(buf *bytes.Buffer, nodeCount uint32) {
	// 6 entries: binary_format_major_version, binary_format_minor_version, database_type, ip_version, node_count, record_size
	buf.WriteByte(byte((7 << 5) | 6))
	writeMMDBString(buf, "binary_format_major_version")
	writeMMDBUint16(buf, 2)
	writeMMDBString(buf, "binary_format_minor_version")
	writeMMDBUint16(buf, 0)
	writeMMDBString(buf, "database_type")
	writeMMDBString(buf, "GeoLite2-Country")
	writeMMDBString(buf, "ip_version")
	writeMMDBUint16(buf, 4)
	writeMMDBString(buf, "node_count")
	writeMMDBUint32(buf, nodeCount)
	writeMMDBString(buf, "record_size")
	writeMMDBUint16(buf, 24)
}

func TestMMDBCountryResolver(t *testing.T) {
	path := buildTestCountryMMDB(t)
	resolver, err := OpenCountryMMDB(path)
	if err != nil {
		t.Fatalf("OpenCountryMMDB: %v", err)
	}
	defer func() { _ = resolver.Close() }()

	tests := []struct {
		name string
		ip   string
		want string
	}{
		{"public country AU", "8.8.8.8", "AU"},
		{"public country US", "140.1.2.3", "US"},
		{"registered country fallback GB", "203.0.113.9", "GB"},
		{"ipv4 mapped ipv6 lookup", "::ffff:140.1.2.3", "US"},
		{"not found range", "230.1.2.3", click.CountryUnknown},
		{"loopback skipped", "127.0.0.1", click.CountryUnknown},
		{"private skipped", "10.0.0.5", click.CountryUnknown},
		{"invalid ip", "not-an-ip", click.CountryUnknown},
		{"empty ip", "", click.CountryUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolver.LookupCountry(tt.ip); got != tt.want {
				t.Errorf("LookupCountry(%q) = %q, want %q", tt.ip, got, tt.want)
			}
		})
	}
}

func TestOpenCountryMMDBRejectsMissingAndCorruptFiles(t *testing.T) {
	if _, err := OpenCountryMMDB(filepath.Join(t.TempDir(), "missing.mmdb")); err == nil {
		t.Fatal("expected error for missing mmdb")
	}
	badPath := filepath.Join(t.TempDir(), "bad.mmdb")
	if err := os.WriteFile(badPath, []byte("not-an-mmdb"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCountryMMDB(badPath); err == nil {
		t.Fatal("expected error for corrupt mmdb")
	}
}

func TestMMDBCountryResolverConcurrentLookupAndIdempotentClose(t *testing.T) {
	path := buildTestCountryMMDB(t)
	resolver, err := OpenCountryMMDB(path)
	if err != nil {
		t.Fatalf("OpenCountryMMDB: %v", err)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				got := resolver.LookupCountry("8.8.8.8")
				if got != "AU" && got != click.CountryUnknown {
					t.Errorf("unexpected country %q", got)
					return
				}
			}
		})
	}

	if err := resolver.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := resolver.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	wg.Wait()

	if got := resolver.LookupCountry("8.8.8.8"); got != click.CountryUnknown {
		t.Fatalf("LookupCountry after Close = %q, want %q", got, click.CountryUnknown)
	}
}
