package main

import "testing"

func TestParseWebUIPort(t *testing.T) {
	cases := []struct {
		name string
		cfg  string
		want string
	}{
		{"default empty", "", defaultWebPort},
		{"quoted port", "web_ui:\n  port: \"8088\"\n", "8088"},
		{"inline comment", "web_ui:\n  port: 9090 # custom\n", "9090"},
		{"invalid port falls back", "web_ui:\n  port: 99999\n", defaultWebPort},
		{"ignore other section", "other:\n  port: 1234\nweb_ui:\n  theme: dark\n", defaultWebPort},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseWebUIPort(tc.cfg); got != tc.want {
				t.Errorf("parseWebUIPort() = %q, want %q", got, tc.want)
			}
		})
	}
}
