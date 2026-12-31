package main

import (
	"testing"
	"time"
)

func TestBackgroundOpsEnabled(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{value: "", want: false},
		{value: "false", want: false},
		{value: "1", want: false},
		{value: "true", want: true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			if got := backgroundOpsEnabled(tc.value); got != tc.want {
				t.Fatalf("backgroundOpsEnabled(%q)=%t, want %t", tc.value, got, tc.want)
			}
		})
	}
}

func TestOpsTickerStartRequiresBackgroundOpsEnabled(t *testing.T) {
	t.Setenv(backgroundOpsEnabledEnv, "")
	ticker := &opsTicker{now: time.Now, listAccountsFn: func() []accountInfo { return nil }}
	ticker.start()
	defer ticker.stop()
	if ticker.started {
		t.Fatal("ticker started while background ops are disabled")
	}
}

func TestOpsTickerStartWhenBackgroundOpsEnabled(t *testing.T) {
	t.Setenv(backgroundOpsEnabledEnv, "true")
	ticker := &opsTicker{now: time.Now, listAccountsFn: func() []accountInfo { return nil }}
	ticker.start()
	defer ticker.stop()
	if !ticker.started {
		t.Fatal("ticker did not start while background ops are enabled")
	}
}
