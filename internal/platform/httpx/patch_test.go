package httpx

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"slices"
	"testing"
)

type samplePatchPayload struct {
	Name    PatchField[string]  `json:"name"`
	Enabled PatchField[bool]    `json:"enabled"`
	Count   PatchField[int]     `json:"count"`
	Tags    PatchField[[]int64] `json:"tags"`
}

func TestPatchFieldThreeStatesAndTypeErrors(t *testing.T) {
	decodeBoth := func(t *testing.T, body string, check func(t *testing.T, decoder string, got samplePatchPayload)) {
		t.Helper()
		var v1 samplePatchPayload
		if err := json.Unmarshal([]byte(body), &v1); err != nil {
			t.Fatalf("json.Unmarshal(%s): %v", body, err)
		}
		check(t, "jsonv1", v1)

		var v2 samplePatchPayload
		if err := jsonv2.Unmarshal([]byte(body), &v2, jsonv2.RejectUnknownMembers(true)); err != nil {
			t.Fatalf("jsonv2.Unmarshal(%s): %v", body, err)
		}
		check(t, "jsonv2", v2)
	}

	t.Run("omitted fields keep zero state", func(t *testing.T) {
		decodeBoth(t, `{}`, func(t *testing.T, d string, got samplePatchPayload) {
			if got.Name.Set || got.Name.Null || got.Name.Err() != nil {
				t.Fatalf("%s: Name = %+v, want unset", d, got.Name)
			}
			if _, ok := got.Name.Value(); ok {
				t.Fatalf("%s: unset Name.Value() returned ok=true", d)
			}
		})
	})

	t.Run("explicit null including whitespace", func(t *testing.T) {
		decodeBoth(t, `{"name": null , "enabled": null}`, func(t *testing.T, d string, got samplePatchPayload) {
			if !got.Name.Set || !got.Name.Null || got.Name.Err() != nil {
				t.Fatalf("%s: Name = %+v, want Set+Null", d, got.Name)
			}
			if _, ok := got.Name.Value(); ok {
				t.Fatalf("%s: null Name.Value() returned ok=true", d)
			}
			if !got.Enabled.Set || !got.Enabled.Null || got.Enabled.Err() != nil {
				t.Fatalf("%s: Enabled = %+v, want Set+Null", d, got.Enabled)
			}
			if _, ok := got.Enabled.Value(); ok {
				t.Fatalf("%s: null Enabled.Value() returned ok=true", d)
			}
		})
	})

	t.Run("explicit zero values stay distinguishable from omitted and null", func(t *testing.T) {
		decodeBoth(t, `{"name":"","enabled":false,"count":0,"tags":[]}`, func(t *testing.T, d string, got samplePatchPayload) {
			if v, ok := got.Name.Value(); !ok || v != "" || got.Name.Null {
				t.Fatalf("%s: Name = %+v, want empty string ok=true", d, got.Name)
			}
			if v, ok := got.Enabled.Value(); !ok || v || got.Enabled.Null {
				t.Fatalf("%s: Enabled = %+v, want false ok=true", d, got.Enabled)
			}
			if v, ok := got.Count.Value(); !ok || v != 0 || got.Count.Null {
				t.Fatalf("%s: Count = %+v, want 0 ok=true", d, got.Count)
			}
			if v, ok := got.Tags.Value(); !ok || len(v) != 0 || v == nil {
				t.Fatalf("%s: Tags = %#v ok=%v, want non-nil empty slice", d, v, ok)
			}
		})
	})

	t.Run("concrete non-zero values", func(t *testing.T) {
		decodeBoth(t, `{"name":"promo","enabled":true,"count":3,"tags":[1,2]}`, func(t *testing.T, d string, got samplePatchPayload) {
			if v, ok := got.Name.Value(); !ok || v != "promo" {
				t.Fatalf("%s: Name = %q ok=%v", d, v, ok)
			}
			if v, ok := got.Enabled.Value(); !ok || !v {
				t.Fatalf("%s: Enabled = %v ok=%v", d, v, ok)
			}
			if v, ok := got.Count.Value(); !ok || v != 3 {
				t.Fatalf("%s: Count = %d ok=%v", d, v, ok)
			}
			if v, ok := got.Tags.Value(); !ok || !slices.Equal(v, []int64{1, 2}) {
				t.Fatalf("%s: Tags = %v ok=%v", d, v, ok)
			}
		})
	})

	t.Run("type mismatch records Err and fails Value without aborting outer decode", func(t *testing.T) {
		decodeBoth(t, `{"name":123,"enabled":"true","count":"5","tags":"bad"}`, func(t *testing.T, d string, got samplePatchPayload) {
			for name, check := range map[string]struct {
				set  bool
				null bool
				err  error
				ok   bool
			}{
				"name":    {got.Name.Set, got.Name.Null, got.Name.Err(), func() bool { _, ok := got.Name.Value(); return ok }()},
				"enabled": {got.Enabled.Set, got.Enabled.Null, got.Enabled.Err(), func() bool { _, ok := got.Enabled.Value(); return ok }()},
				"count":   {got.Count.Set, got.Count.Null, got.Count.Err(), func() bool { _, ok := got.Count.Value(); return ok }()},
				"tags":    {got.Tags.Set, got.Tags.Null, got.Tags.Err(), func() bool { _, ok := got.Tags.Value(); return ok }()},
			} {
				if !check.set || check.null || check.err == nil || check.ok {
					t.Fatalf("%s: field %s = %+v, want Set=true Null=false Err!=nil Value.ok=false", d, name, check)
				}
			}
		})
	})

	t.Run("reuse resets previous null or error state", func(t *testing.T) {
		var f PatchField[string]
		if err := f.UnmarshalJSON([]byte(`123`)); err != nil || f.Err() == nil {
			t.Fatalf("first decode err=%v f.Err=%v", err, f.Err())
		}
		if err := f.UnmarshalJSON([]byte(`null`)); err != nil || !f.Null || f.Err() != nil {
			t.Fatalf("second decode f=%+v err=%v", f, err)
		}
		if err := f.UnmarshalJSON([]byte(`"ok"`)); err != nil || f.Null || f.Err() != nil {
			t.Fatalf("third decode f=%+v err=%v", f, err)
		}
		if v, ok := f.Value(); !ok || v != "ok" {
			t.Fatalf("final Value = (%q, %v), want (ok, true)", v, ok)
		}
	})
}
