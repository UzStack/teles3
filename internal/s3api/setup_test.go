package s3api

import "testing"

func TestValidEndpoint(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "https://s3.a.uz": true, "http://1.2.3.4:9000/": true,
		"s3.a.uz": false, "ftp://a.uz": false, "https://a.uz/bucket": false} {
		if (ValidEndpoint(v) == nil) != ok {
			t.Errorf("%q: ok=%v", v, !ok)
		}
	}
}

func TestNewCredentials(t *testing.T) {
	a, b := NewCredentials(), NewCredentials()
	if len(a.AccessKey) != 20 || len(a.SecretKey) < 40 || a == b {
		t.Fatalf("weak or repeated keys: %+v", a)
	}
}
