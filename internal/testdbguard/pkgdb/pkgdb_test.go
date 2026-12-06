package pkgdb

import (
	"strings"
	"testing"
)

func TestName(t *testing.T) {
	tests := []struct {
		base, pkg, want, wantErr string
	}{
		{base: "grbpwr_test", pkg: "library", want: "grbpwr_library_test"},
		{base: "orders_test", pkg: "tech_card2", want: "orders_tech_card2_test"},
		{base: "grbpwr", pkg: "library", wantErr: "must end with _test"},
		{base: "grbpwr_beta", pkg: "library", wantErr: "must end with _test"},
		{base: "grbpwr_test", pkg: "Library", wantErr: "lowercase"},
		{base: "grbpwr_test", pkg: "x`; DROP", wantErr: "lowercase"},
		{base: "grbpwr_test", pkg: "", wantErr: "lowercase"},
		{base: strings.Repeat("a", 60) + "_test", pkg: "library", wantErr: "64"},
	}
	for _, tt := range tests {
		got, err := Name(tt.base, tt.pkg)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Name(%q, %q) error = %v, want %q", tt.base, tt.pkg, err, tt.wantErr)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("Name(%q, %q) = %q, %v; want %q", tt.base, tt.pkg, got, err, tt.want)
		}
	}
}
