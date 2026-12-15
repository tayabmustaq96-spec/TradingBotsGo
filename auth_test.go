package main

import "testing"

func TestTokenRejected(t *testing.T) {
	cases := []struct {
		out  map[string]any
		code int
		want bool
	}{
		{map[string]any{"status": false, "message": "Invalid Token", "errorcode": "AG8001"}, 200, true},
		{map[string]any{"errorcode": "AG8002"}, 200, true},
		{nil, 401, true},
		{nil, 403, true},
		{map[string]any{"status": false, "errorcode": "AB1004"}, 200, false},
		{map[string]any{"status": true}, 200, false},
	}
	for _, c := range cases {
		if got := tokenRejected(c.out, c.code); got != c.want {
			t.Errorf("tokenRejected(%v, %d) = %v, want %v", c.out, c.code, got, c.want)
		}
	}
}
