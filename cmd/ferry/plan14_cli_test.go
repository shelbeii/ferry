package main

import "testing"

func TestParseSilenceMinutes(t *testing.T) {
	cases := []struct {
		in   string
		want int
		bad  bool
	}{
		{"30m", 30, false},
		{"2h", 120, false},
		{"1d", 1440, false},
		{"45", 45, false},
		{"10s", 0, true},
		{"", 0, true},
		{"-5m", 0, true},
	}
	for _, tc := range cases {
		got, err := parseSilenceMinutes(tc.in)
		if tc.bad && err == nil {
			t.Errorf("parseSilenceMinutes(%q) 应报错，返回 %d", tc.in, got)
		}
		if !tc.bad && (err != nil || got != tc.want) {
			t.Errorf("parseSilenceMinutes(%q) = %d, %v; want %d", tc.in, got, err, tc.want)
		}
	}
}
