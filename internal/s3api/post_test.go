package s3api

import (
	"testing"
	"time"
)

func TestPostPolicyConditions(t *testing.T) {
	p, err := parsePostPolicy([]byte(`{"expiration":"2030-01-01T00:00:00.000Z","conditions":[
		{"bucket":"media"},["starts-with","$key","uploads/"],["eq","$x-amz-date","20261217T000000Z"],
		["content-length-range",1,"1000"],["starts-with","$Content-Type",""]]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !p.expiration.Equal(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)) || p.minSize != 1 || p.maxSize != 1000 {
		t.Fatalf("parsed %+v", p)
	}
	ok := map[string]string{"key": "uploads/a.mp4", "x-amz-date": "20261217T000000Z", "content-type": "video/mp4", "policy": "x", "x-amz-signature": "y", "x-ignore-me": "1"}
	if e := p.check("media", "uploads/a.mp4", ok); e != nil {
		t.Fatalf("valid form refused: %s", e.Message)
	}
	if e := p.check("other", "uploads/a.mp4", ok); e == nil {
		t.Fatal("other bucket accepted")
	}
	if e := p.check("media", "private/a.mp4", ok); e == nil {
		t.Fatal("key outside the allowed prefix accepted")
	}
	extra := map[string]string{"key": "uploads/a", "x-amz-date": "20261217T000000Z", "x-amz-meta-owner": "me"}
	if e := p.check("media", "uploads/a", extra); e == nil {
		t.Fatal("field not in the policy accepted")
	}
	for _, bad := range []string{`{"conditions":[]}`, `{"expiration":"2030-01-01T00:00:00Z","conditions":[["in","$key","a"]]}`,
		`{"expiration":"2030-01-01T00:00:00Z","conditions":[["content-length-range",10,1]]}`} {
		if _, err := parsePostPolicy([]byte(bad)); err == nil {
			t.Errorf("policy %s accepted", bad)
		}
	}
}
