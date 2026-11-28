package analytics

import (
	"errors"
	"math"
	"testing"

	"ori/internal/link"
)

func TestValidateOverviewDays(t *testing.T) {
	for _, valid := range []int{OverviewDays7, OverviewDays30, OverviewDays90} {
		if err := ValidateOverviewDays(valid); err != nil {
			t.Errorf("ValidateOverviewDays(%d) unexpected err: %v", valid, err)
		}
	}

	for _, invalid := range []int{-1, 0, 1, 14, 60, 91, 365} {
		err := ValidateOverviewDays(invalid)
		if err == nil {
			t.Errorf("ValidateOverviewDays(%d) = nil, want ValidationError", invalid)
			continue
		}
		var verr *link.ValidationError
		if !errors.As(err, &verr) || verr.Field != "days" {
			t.Errorf("ValidateOverviewDays(%d) = %v, want *link.ValidationError{Field: days}", invalid, err)
		}
	}
}

func TestComputeChangePct(t *testing.T) {
	tests := []struct {
		name     string
		current  int64
		previous int64
		wantNil  bool
		want     float64
	}{
		{name: "zero previous returns nil", current: 100, previous: 0, wantNil: true},
		{name: "negative previous returns nil", current: 100, previous: -5, wantNil: true},
		{name: "both zero returns nil", current: 0, previous: 0, wantNil: true},
		{name: "positive growth", current: 150, previous: 100, want: 50.0},
		{name: "fractional rounding to 1 decimal", current: 10, previous: 3, want: 233.3},
		{name: "negative decline", current: 75, previous: 100, want: -25.0},
		{name: "full drop", current: 0, previous: 40, want: -100.0},
		{name: "flat zero avoids negative zero", current: 100, previous: 100, want: 0.0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeChangePct(tc.current, tc.previous)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("ComputeChangePct(%d, %d) = %v, want nil", tc.current, tc.previous, *got)
				}
				return
			}
			if got == nil {
				t.Fatalf("ComputeChangePct(%d, %d) = nil, want %v", tc.current, tc.previous, tc.want)
			}
			if *got != tc.want {
				t.Fatalf("ComputeChangePct(%d, %d) = %v, want %v", tc.current, tc.previous, *got, tc.want)
			}
			if *got == 0 && math.Signbit(*got) {
				t.Fatalf("ComputeChangePct(%d, %d) returned -0.0", tc.current, tc.previous)
			}
		})
	}
}
