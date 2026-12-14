package main

import "testing"

func TestHealthcheckURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{":8080", "http://127.0.0.1:8080/v1/health"},
		{"0.0.0.0:8080", "http://127.0.0.1:8080/v1/health"},
		{"[::]:8080", "http://[::1]:8080/v1/health"},
		{"127.0.0.1:18086", "http://127.0.0.1:18086/v1/health"},
		{"[::1]:9090", "http://[::1]:9090/v1/health"},
	}
	for _, tc := range cases {
		got, err := healthcheckURL(tc.in)
		if err != nil {
			t.Fatalf("healthcheckURL(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("healthcheckURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
