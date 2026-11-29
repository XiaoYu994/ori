package link

import (
	"errors"
	"fmt"
	"testing"
)

func TestNormalizeBulkRequest(t *testing.T) {
	codes, tags, err := NormalizeBulkRequest(BulkActionRequest{
		Action: BulkActionDisable,
		Codes:  []string{" AbC12345 ", "XyZ98765", "AbC12345"},
	})
	if err != nil {
		t.Fatalf("NormalizeBulkRequest(disable) = %v", err)
	}
	if len(codes) != 2 || codes[0] != "AbC12345" || codes[1] != "XyZ98765" || len(tags) != 0 {
		t.Fatalf("got (%v, %v)", codes, tags)
	}

	codes, tags, err = NormalizeBulkRequest(BulkActionRequest{
		Action: BulkActionAddTags,
		Codes:  []string{"AbC12345"},
		TagIDs: []int64{9, 2, 9},
	})
	if err != nil {
		t.Fatalf("NormalizeBulkRequest(add_tags) = %v", err)
	}
	if len(codes) != 1 || len(tags) != 2 || tags[0] != 2 || tags[1] != 9 {
		t.Fatalf("got (%v, %v)", codes, tags)
	}

	var overLimit []string
	for i := range MaxBulkActionCodes + 1 {
		overLimit = append(overLimit, fmt.Sprintf("Code%04d", i))
	}
	cases := []struct {
		name  string
		req   BulkActionRequest
		field string
	}{
		{name: "bad action", req: BulkActionRequest{Action: "drop", Codes: []string{"AbC12345"}}, field: "action"},
		{name: "empty codes", req: BulkActionRequest{Action: BulkActionEnable}, field: "codes"},
		{name: "blank code", req: BulkActionRequest{Action: BulkActionEnable, Codes: []string{"  "}}, field: "codes"},
		{name: "too many codes", req: BulkActionRequest{Action: BulkActionEnable, Codes: overLimit}, field: "codes"},
		{name: "missing tags on add_tags", req: BulkActionRequest{Action: BulkActionAddTags, Codes: []string{"AbC12345"}}, field: "tag_ids"},
		{name: "tags on disable", req: BulkActionRequest{Action: BulkActionDisable, Codes: []string{"AbC12345"}, TagIDs: []int64{1}}, field: "tag_ids"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := NormalizeBulkRequest(tc.req)
			verr, ok := errors.AsType[*ValidationError](err)
			if !ok || verr.Field != tc.field {
				t.Fatalf("err = %v, want ValidationError on %q", err, tc.field)
			}
		})
	}
}
