package main

import (
	"testing"
	"time"
)

func TestParseIdleGrace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   string
		want    time.Duration
		wantErr bool
	}{
		{name: "production default", want: 30 * time.Minute},
		{name: "pilot override", value: "2m", want: 2 * time.Minute},
		{name: "subsecond", value: "500ms", wantErr: true},
		{name: "zero", value: "0s", wantErr: true},
		{name: "negative", value: "-1s", wantErr: true},
		{name: "unrepresentable KEDA seconds", value: "2147483648s", wantErr: true},
		{name: "invalid", value: "nope", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseIdleGrace(tc.value)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("parseIdleGrace(%q) = %s, %v; want %s, error=%t", tc.value, got, err, tc.want, tc.wantErr)
			}
		})
	}
}
