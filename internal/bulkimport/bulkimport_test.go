package bulkimport

import (
	"errors"
	"strings"
	"testing"
	"time"

	"ori/internal/tenant"
)

func TestErrorCodesSorted(t *testing.T) {
	codes := ErrorCodes()
	if len(codes) != 4 {
		t.Fatalf("len(ErrorCodes()) = %d, want 4", len(codes))
	}
	for i := 1; i < len(codes); i++ {
		if codes[i-1] >= codes[i] {
			t.Fatalf("ErrorCodes not strictly ascending: %v", codes)
		}
	}
}

func TestNormalizeFilename(t *testing.T) {
	if got, err := NormalizeFilename(""); err != nil || got != DefaultImportFilename {
		t.Fatalf("empty = (%q, %v), want (%q, nil)", got, err, DefaultImportFilename)
	}
	if got, err := NormalizeFilename(`C:\fakepath\evil";links.csv`); err != nil || got != "evillinks.csv" {
		t.Fatalf("windows path = (%q, %v)", got, err)
	}
	if _, err := NormalizeFilename(strings.Repeat("a", MaxFilenameBytes+1) + ".csv"); !errors.Is(err, ErrInvalidFilename) {
		t.Fatalf("too long err = %v, want ErrInvalidFilename", err)
	}
	if _, err := NormalizeFilename(string([]byte{0xff, 0xfe})); !errors.Is(err, ErrInvalidFilename) {
		t.Fatalf("invalid utf8 err = %v, want ErrInvalidFilename", err)
	}
}

func TestParseCSV(t *testing.T) {
	t.Run("strips_bom_supports_case_insensitive_and_errors_csv_columns", func(t *testing.T) {
		raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte("Row_Number,URL,Title,Expires_At,Tags,Error_Code,Error_Message\n"+
			"42,\"https://example.com/a\",\"First\",2099-01-01T00:00:00Z,\"promo;vip\",\"INVALID_URL\",\"old err\"\n"+
			"43,https://example.com/b\n")...)

		rows, err := ParseCSV(raw)
		if err != nil {
			t.Fatalf("ParseCSV error: %v", err)
		}
		if len(rows) != 2 {
			t.Fatalf("len(rows) = %d, want 2", len(rows))
		}
		if rows[0].RowNumber != 1 || rows[0].RawURL != "https://example.com/a" || rows[0].RawTitle != "First" || rows[0].RawTags != "promo;vip" {
			t.Fatalf("row 0 = %+v", rows[0])
		}
		if rows[1].RowNumber != 2 || rows[1].RawURL != "https://example.com/b" || rows[1].RawTitle != "" {
			t.Fatalf("row 1 = %+v", rows[1])
		}
	})

	t.Run("rejects_invalid_headers_empty_invalid_utf8_and_row_limit", func(t *testing.T) {
		badCases := []struct {
			name string
			raw  []byte
			want error
		}{
			{name: "empty", raw: []byte("   \n"), want: ErrInvalidCSV},
			{name: "header only", raw: []byte("url,title\n"), want: ErrInvalidCSV},
			{name: "missing url column", raw: []byte("title,tags\nhi,vip\n"), want: ErrInvalidCSV},
			{name: "unknown column", raw: []byte("url,bogus\nhttps://a.com,1\n"), want: ErrInvalidCSV},
			{name: "duplicate column", raw: []byte("url,URL\nhttps://a.com,https://b.com\n"), want: ErrInvalidCSV},
			{name: "extra column in data row", raw: []byte("url\nhttps://a.com,extra\n"), want: ErrInvalidCSV},
			{name: "invalid utf8", raw: []byte{'u', 'r', 'l', '\n', 0xff}, want: ErrInvalidCSV},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := ParseCSV(tc.raw); !errors.Is(err, tc.want) {
					t.Fatalf("%s: err = %v, want %v", tc.name, err, tc.want)
				}
			})
		}

		var b strings.Builder
		b.WriteString("url\n")
		for range tenant.DefaultMaxImportRows + 1 {
			b.WriteString("https://example.com\n")
		}
		if _, err := ParseCSV([]byte(b.String())); !errors.Is(err, ErrRowLimitExceeded) {
			t.Fatalf("row limit err = %v, want ErrRowLimitExceeded", err)
		}
	})
}

func TestValidateRow(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	valid, failure := ValidateRow(ParsedRow{
		RowNumber:  1,
		RawURL:     "  https://example.com/path ",
		RawTitle:   "  Campaign ",
		RawExpires: "2026-12-01T00:00:00+08:00",
		RawTags:    "VIP ; promo ; ; vip",
	}, now)
	if failure != nil {
		t.Fatalf("unexpected failure: %+v", failure)
	}
	if valid.URL != "https://example.com/path" || valid.Title != "Campaign" {
		t.Fatalf("normalized = %+v", valid)
	}
	if valid.ExpiresAt == nil || !valid.ExpiresAt.Equal(time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)) {
		t.Fatalf("ExpiresAt = %v", valid.ExpiresAt)
	}
	if len(valid.TagNames) != 2 || valid.TagNames[0] != "VIP" || valid.TagNames[1] != "promo" {
		t.Fatalf("TagNames = %v", valid.TagNames)
	}

	failCases := []struct {
		name string
		row  ParsedRow
		want string
	}{
		{name: "bad url", row: ParsedRow{RowNumber: 1, RawURL: "ftp://example.com"}, want: "INVALID_URL"},
		{name: "bad title control char", row: ParsedRow{RowNumber: 2, RawURL: "https://a.com", RawTitle: "bad\ntitle"}, want: "INVALID_TITLE"},
		{name: "bad expires format", row: ParsedRow{RowNumber: 3, RawURL: "https://a.com", RawExpires: "tomorrow"}, want: "INVALID_EXPIRES_AT"},
		{name: "past expires", row: ParsedRow{RowNumber: 4, RawURL: "https://a.com", RawExpires: "2026-11-29T11:59:59Z"}, want: "INVALID_EXPIRES_AT"},
		{name: "bad tag name", row: ParsedRow{RowNumber: 5, RawURL: "https://a.com", RawTags: strings.Repeat("x", 51)}, want: "INVALID_TAG_NAME"},
		{name: "too many tags", row: ParsedRow{RowNumber: 6, RawURL: "https://a.com", RawTags: "t1;t2;t3;t4;t5;t6;t7;t8;t9;t10;t11"}, want: "INVALID_TAG_IDS"},
	}
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			_, gotFail := ValidateRow(tc.row, now)
			if gotFail == nil || gotFail.ErrorCode != tc.want {
				t.Fatalf("gotFail = %+v, want ErrorCode %q", gotFail, tc.want)
			}
		})
	}
}
