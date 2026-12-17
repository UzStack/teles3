package s3api

import "testing"

// mcDownload is what `mc anonymous set download alias/media/videos/` sends.
const mcDownload = `{"Version":"2012-10-17","Statement":[
 {"Effect":"Allow","Principal":{"AWS":["*"]},"Action":["s3:GetBucketLocation"],"Resource":["arn:aws:s3:::media"]},
 {"Effect":"Allow","Principal":{"AWS":["*"]},"Action":["s3:ListBucket"],"Resource":["arn:aws:s3:::media"],"Condition":{"StringLike":{"s3:prefix":["videos/*"]}}},
 {"Effect":"Allow","Principal":{"AWS":["*"]},"Action":["s3:GetObject"],"Resource":["arn:aws:s3:::media/videos/*"]}]}`

func TestPolicyAllowsOnlyWhatItOpens(t *testing.T) {
	p, apiError := parsePolicy("media", []byte(mcDownload))
	if apiError != nil {
		t.Fatal(apiError.Message)
	}
	cases := []struct {
		action, resource, prefix string
		want                     bool
	}{
		{actionGetObject, "arn:aws:s3:::media/videos/a.mp4", "", true},
		{actionGetObject, "arn:aws:s3:::media/videos/sub/b.mp4", "", true},
		{actionGetObject, "arn:aws:s3:::media/private.txt", "", false},
		{actionListBucket, "arn:aws:s3:::media", "videos/", true},
		{actionListBucket, "arn:aws:s3:::media", "", false},
		{actionGetLocation, "arn:aws:s3:::media", "", true},
		{actionGetObject, "arn:aws:s3:::other/videos/a.mp4", "", false},
	}
	for _, c := range cases {
		if got := p.allows(c.action, c.resource, c.prefix); got != c.want {
			t.Errorf("allows(%s, %s, %q) = %v, want %v", c.action, c.resource, c.prefix, got, c.want)
		}
	}
}

func TestPolicyRejectsWritesAndOtherBuckets(t *testing.T) {
	bad := map[string]string{
		"write":     `{"Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:PutObject","Resource":"arn:aws:s3:::media/*"}]}`,
		"bucket":    `{"Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::mediax/*"}]}`,
		"deny":      `{"Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::media/*"}]}`,
		"principal": `{"Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::1:root"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::media/*"}]}`,
		"empty":     `{"Statement":[]}`,
		"json":      `{`,
	}
	for name, raw := range bad {
		if _, apiError := parsePolicy("media", []byte(raw)); apiError == nil {
			t.Errorf("%s policy accepted", name)
		}
	}
}

func TestWildcardMatch(t *testing.T) {
	cases := []struct {
		p, s string
		want bool
	}{
		{"a/*", "a/b/c", true},
		{"a/*", "b/c", false},
		{"*.mp4", "x/y.mp4", true},
		{"a?c", "abc", true},
		{"a?c", "ac", false},
		{"*", "", true},
		{"a*b*c", "aXbYc", true},
		{"a*b*c", "aXbY", false},
	}
	for _, c := range cases {
		if got := wildcardMatch(c.p, c.s); got != c.want {
			t.Errorf("wildcardMatch(%q, %q) = %v", c.p, c.s, got)
		}
	}
}

func TestPublicPolicyRoundTrip(t *testing.T) {
	raw := PublicPolicy("media", []string{"videos/", "kino.mp4"})
	p, apiError := parsePolicy("media", []byte(raw))
	if apiError != nil {
		t.Fatal(apiError.Message)
	}
	if !p.allows(actionGetObject, "arn:aws:s3:::media/videos/a.mp4", "") || !p.allows(actionGetObject, "arn:aws:s3:::media/kino.mp4", "") {
		t.Fatal("opened paths are not readable")
	}
	if p.allows(actionGetObject, "arn:aws:s3:::media/other.mp4", "") || p.allows(actionListBucket, "arn:aws:s3:::media", "") {
		t.Fatal("policy opens more than asked")
	}
	got, err := PublicPrefixes("media", raw)
	if err != nil || len(got) != 2 || got[0] != "kino.mp4" || got[1] != "videos/" {
		t.Fatalf("PublicPrefixes = %v, %v", got, err)
	}
	// mc's own policy reads back the same way.
	if got, _ := PublicPrefixes("media", mcDownload); len(got) != 1 || got[0] != "videos/" {
		t.Fatalf("mc policy prefixes = %v", got)
	}
	whole := PublicPolicy("media", []string{"", "videos/"})
	if got, _ := PublicPrefixes("media", whole); len(got) != 1 || got[0] != "" {
		t.Fatalf("whole bucket prefixes = %v", got)
	}
	if PublicPolicy("media", nil) != "" {
		t.Fatal("no prefixes must mean no policy")
	}
}
