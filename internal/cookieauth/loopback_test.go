package cookieauth

import "testing"

func TestCheckLoopback(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8767", "localhost:8767", "[::1]:8767"} {
		if err := CheckLoopback(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:8767", ":8767", "100.64.0.1:8767", "example.com:80", "127.0.0.1"} {
		if CheckLoopback(bad) == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestParseUpstream(t *testing.T) {
	if u, err := ParseUpstream("http://127.0.0.1:8765/"); err != nil || u.String() != "http://127.0.0.1:8765" {
		t.Errorf("%v %v", u, err)
	}
	for _, bad := range []string{"https://x:1", "http://", "http://x:1/path", "http://x:1?q=1"} {
		if _, err := ParseUpstream(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}
