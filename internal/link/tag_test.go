package link

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestValidateTagName(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr string
	}{
		{name: "trimmed", raw: "  营销活动 \n", want: "营销活动"},
		{name: "exact 50 bytes", raw: strings.Repeat("a", MaxTagNameBytes), want: strings.Repeat("a", MaxTagNameBytes)},
		{name: "empty", raw: "   \t ", wantErr: "must not be empty"},
		{name: "over 50 bytes", raw: strings.Repeat("标", 17), wantErr: "longer than"},
		{name: "control char", raw: "a\nb", wantErr: "control characters"},
		{name: "invalid utf8", raw: "a\xffb", wantErr: "valid UTF-8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateTagName(tt.raw)
			if tt.wantErr != "" {
				verr, ok := errors.AsType[*ValidationError](err)
				if !ok || verr.Field != "name" || !strings.Contains(verr.Reason, tt.wantErr) {
					t.Fatalf("ValidateTagName(%q) = (%q, %v), want ValidationError(name, %q)", tt.raw, got, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateTagName(%q) err = %v", tt.raw, err)
			}
			if got != tt.want {
				t.Errorf("ValidateTagName(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestValidateTagColor(t *testing.T) {
	gotDefault, err := ValidateTagColor("")
	if err != nil || gotDefault != DefaultTagColor {
		t.Fatalf("ValidateTagColor(\"\") = (%q, %v), want (%q, nil)", gotDefault, err, DefaultTagColor)
	}
	for _, c := range AllTagColors() {
		if !c.Valid() {
			t.Errorf("color %q.Valid() = false", c)
		}
		got, err := ValidateTagColor(string(c))
		if err != nil || got != c {
			t.Errorf("ValidateTagColor(%q) = (%q, %v)", c, got, err)
		}
	}
	if _, err := ValidateTagColor("neon"); err == nil {
		t.Fatal("ValidateTagColor(\"neon\") = nil, want error")
	}
}

func TestNormalizeTagIDs(t *testing.T) {
	gotNil, err := NormalizeTagIDs(nil, MaxTagsPerLink)
	if err != nil || gotNil != nil {
		t.Fatalf("NormalizeTagIDs(nil) = (%v, %v), want (nil, nil)", gotNil, err)
	}
	gotEmpty, err := NormalizeTagIDs([]int64{}, MaxTagsPerLink)
	if err != nil || gotEmpty == nil || len(gotEmpty) != 0 {
		t.Fatalf("NormalizeTagIDs([]) = (%v, %v), want non-nil empty", gotEmpty, err)
	}

	got, err := NormalizeTagIDs([]int64{9, 3, 9, 1, 3}, MaxTagsPerLink)
	if err != nil {
		t.Fatalf("NormalizeTagIDs err = %v", err)
	}
	want := []int64{1, 3, 9}
	if !slices.Equal(got, want) {
		t.Errorf("NormalizeTagIDs = %v, want %v", got, want)
	}

	for _, bad := range [][]int64{{0}, {-2}, {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}} {
		if _, err := NormalizeTagIDs(bad, MaxTagsPerLink); err == nil {
			t.Errorf("NormalizeTagIDs(%v) = nil, want error", bad)
		}
	}
}

func TestTagHelpers(t *testing.T) {
	if !TagMatchAll.Valid() || !TagMatchAny.Valid() || TagMatchMode("xor").Valid() {
		t.Fatal("TagMatchMode.Valid() mismatch")
	}
	if !(TagUpdate{}).Empty() {
		t.Fatal("zero TagUpdate should be empty")
	}
	name := "ops"
	if (TagUpdate{Name: &name}).Empty() {
		t.Fatal("TagUpdate with Name should not be empty")
	}
	tags := []int64{}
	if (Update{TagIDs: &tags}).Empty() {
		t.Fatal("Update with TagIDs should not be empty")
	}
}
