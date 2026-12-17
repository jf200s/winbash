package client

import (
	"testing"
	"time"
)

func TestRequestTimeoutMS(t *testing.T) {
	for _, tt := range []struct {
		timeout time.Duration
		want    int
	}{
		{-1, 0},
		{0, 0},
		{time.Nanosecond, 1},
		{time.Millisecond, 1},
		{2500 * time.Microsecond, 2},
		{300 * time.Second, 300000},
	} {
		if got := requestTimeoutMS(tt.timeout); got != tt.want {
			t.Errorf("requestTimeoutMS(%s) = %d, want %d", tt.timeout, got, tt.want)
		}
	}
}
