package cli

import (
	"net/url"
	"testing"
)

func TestDeviceVerificationOriginWithExplicitDefaultPort(t *testing.T) {
	configured := "https://worktrail.example:443"
	for _, tc := range []struct {
		verification string
		want         bool
	}{
		{"https://worktrail.example/device", true},
		{"https://Worktrail.Example:443/device", true},
		{"https://worktrail.example:0443/device", true},
		{"http://worktrail.example:443/device", false},
		{"https://worktrail.example:8443/device", false},
		{"https://another.example/device", false},
	} {
		verification, err := url.Parse(tc.verification)
		if err != nil {
			t.Fatal(err)
		}
		if got := sameServerOrigin(configured, verification); got != tc.want {
			t.Errorf("verification origin %q accepted = %v, want %v", tc.verification, got, tc.want)
		}
	}
}
