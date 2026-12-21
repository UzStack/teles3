package s3api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"teles3/internal/meta"
)

const (
	actionGetObject   = "s3:GetObject"
	actionListBucket  = "s3:ListBucket"
	actionGetLocation = "s3:GetBucketLocation"
	arnPrefix         = "arn:aws:s3:::"
	maxPolicySize     = 20 << 10
)

// publicActions are what a policy may open to anonymous users: reading only.
// Anonymous writes would let anyone fill the owner's storage accounts.
var publicActions = map[string]bool{actionGetObject: true, actionListBucket: true, actionGetLocation: true}

// bucketPolicy is the subset of the AWS policy language that
// `mc anonymous set download|none` and the AWS SDKs produce.
type bucketPolicy struct {
	Version   string      `json:"Version,omitempty"`
	ID        string      `json:"Id,omitempty"`
	Statement []statement `json:"Statement"`
}

type statement struct {
	Sid       string                           `json:"Sid,omitempty"`
	Effect    string                           `json:"Effect"`
	Principal principal                        `json:"Principal"`
	Action    stringList                       `json:"Action"`
	Resource  stringList                       `json:"Resource"`
	Condition map[string]map[string]stringList `json:"Condition,omitempty"`
}

// stringList is a JSON string or array of strings.
type stringList []string

func (l *stringList) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*l = stringList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return errors.New("expected a string or a list of strings")
	}
	*l = many
	return nil
}

// principal accepts "*" and {"AWS": "*" | ["*"]}; it records whether the
// statement is for everyone.
type principal struct{ everyone bool }

func (p *principal) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		p.everyone = one == "*"
		return nil
	}
	var m map[string]stringList
	if err := json.Unmarshal(b, &m); err != nil {
		return errors.New("unrecognized Principal")
	}
	for _, v := range m["AWS"] {
		if v == "*" {
			p.everyone = true
		}
	}
	return nil
}

func (p principal) MarshalJSON() ([]byte, error) {
	if p.everyone {
		return []byte(`{"AWS":["*"]}`), nil
	}
	return []byte(`{}`), nil
}

func malformedPolicy(format string, args ...any) *APIError {
	return apiErr(http.StatusBadRequest, "MalformedPolicy", fmt.Sprintf(format, args...))
}

// parsePolicy validates a policy for bucket. Only "Allow everyone to read"
// statements are accepted, so a stored policy can never grant more.
func parsePolicy(bucket string, raw []byte) (bucketPolicy, *APIError) {
	var p bucketPolicy
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, malformedPolicy("Policy is not valid JSON: %v", err)
	}
	if len(p.Statement) == 0 {
		return p, malformedPolicy("Policy has no statements")
	}
	for _, st := range p.Statement {
		if st.Effect != "Allow" {
			return p, malformedPolicy("Only Allow statements are supported")
		}
		if !st.Principal.everyone {
			return p, malformedPolicy("Only the anonymous principal \"*\" is supported: this gateway has a single user")
		}
		for _, a := range st.Action {
			if !publicActions[a] {
				return p, malformedPolicy("Action %s cannot be made public: only reading is (mc anonymous set download)", a)
			}
		}
		for _, r := range st.Resource {
			if r != arnPrefix+bucket && !strings.HasPrefix(r, arnPrefix+bucket+"/") {
				return p, malformedPolicy("Resource %s is outside bucket %s", r, bucket)
			}
		}
		for op, keys := range st.Condition {
			if op != "StringEquals" && op != "StringLike" {
				return p, malformedPolicy("Condition %s is not supported", op)
			}
			for k := range keys {
				if k != "s3:prefix" {
					return p, malformedPolicy("Condition key %s is not supported", k)
				}
			}
		}
	}
	return p, nil
}

// allows reports whether the policy lets anyone do action on resource; prefix
// is the listing prefix, checked against s3:prefix conditions.
func (p bucketPolicy) allows(action, resource, prefix string) bool {
	for _, st := range p.Statement {
		if st.Effect == "Allow" && st.Principal.everyone && matchesAny(st.Action, action, false) &&
			matchesAny(st.Resource, resource, true) && conditionsHold(st.Condition, prefix) {
			return true
		}
	}
	return false
}

func matchesAny(patterns []string, s string, wildcards bool) bool {
	for _, p := range patterns {
		if p == s || (wildcards && wildcardMatch(p, s)) {
			return true
		}
	}
	return false
}

func conditionsHold(cond map[string]map[string]stringList, prefix string) bool {
	for op, keys := range cond {
		for _, values := range keys {
			if !matchesAny(values, prefix, op == "StringLike") {
				return false
			}
		}
	}
	return true
}

// wildcardMatch matches AWS policy patterns: * is any run of characters,
// slashes included, and ? is one character.
func wildcardMatch(pattern, s string) bool {
	p, str := []rune(pattern), []rune(s)
	pi, si, star, mark := 0, 0, -1, 0
	for si < len(str) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == str[si]):
			pi++
			si++
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, si
			pi++
		case star >= 0:
			pi = star + 1
			mark++
			si = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// anonymousAction is the permission an unsigned request needs, or "" when
// such a request can never be public.
func anonymousAction(rq *request) (action, resource, prefix string) {
	m := rq.r.Method
	if (m != http.MethodGet && m != http.MethodHead) || rq.bucket == "" {
		return "", "", ""
	}
	if rq.key != "" {
		for k := range rq.q {
			// response-* overrides and partNumber read the object; any other
			// subresource (tagging, acl, uploadId ...) is not public.
			if !strings.HasPrefix(k, "response-") && k != "partNumber" && k != "x-id" {
				return "", "", ""
			}
		}
		return actionGetObject, arnPrefix + rq.bucket + "/" + rq.key, ""
	}
	switch {
	case m == http.MethodGet && rq.has("location"):
		return actionGetLocation, arnPrefix + rq.bucket, ""
	case m == http.MethodHead, rq.q.Get("list-type") == "2", onlyListParams(rq.q):
		return actionListBucket, arnPrefix + rq.bucket, rq.q.Get("prefix")
	}
	return "", "", ""
}

// anonymousAllowed decides an unsigned request from the bucket's policy.
func (s *Server) anonymousAllowed(rq *request) bool {
	action, resource, prefix := anonymousAction(rq)
	if action == "" {
		return false
	}
	raw, err := s.meta.BucketPolicy(rq.ctx(), rq.bucket)
	if err != nil {
		if !errors.Is(err, meta.ErrNotFound) {
			s.log.Error("read bucket policy", "bucket", rq.bucket, "err", err)
		}
		return false
	}
	p, apiError := parsePolicy(rq.bucket, []byte(raw))
	if apiError != nil {
		s.log.Error("stored bucket policy is invalid", "bucket", rq.bucket, "err", apiError.Message)
		return false
	}
	return p.allows(action, resource, prefix)
}

func (s *Server) getBucketPolicy(rq *request) *APIError {
	raw, err := s.meta.BucketPolicy(rq.ctx(), rq.bucket)
	if errors.Is(err, meta.ErrNotFound) {
		return errNoSuchPolicy
	}
	if err != nil {
		return s.internal(rq, err)
	}
	rq.w.Header().Set("Content-Type", "application/json")
	rq.w.WriteHeader(http.StatusOK)
	_, _ = rq.w.Write([]byte(raw))
	return nil
}

func (s *Server) putBucketPolicy(rq *request) *APIError {
	body, apiError := readBody(rq, maxPolicySize)
	if apiError != nil {
		return apiError
	}
	if _, apiError := parsePolicy(rq.bucket, body); apiError != nil {
		return apiError
	}
	if err := s.meta.SetBucketPolicy(rq.ctx(), rq.bucket, string(body)); err != nil {
		return s.internal(rq, err)
	}
	s.log.Info("bucket policy set", "bucket", rq.bucket)
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) deleteBucketPolicy(rq *request) *APIError {
	if err := s.meta.DeleteBucketPolicy(rq.ctx(), rq.bucket); err != nil {
		return s.internal(rq, err)
	}
	s.log.Info("bucket policy removed", "bucket", rq.bucket)
	rq.w.WriteHeader(http.StatusNoContent)
	return nil
}

// PublicPrefixes lists the key prefixes a stored policy lets anyone read;
// "" is the whole bucket.
func PublicPrefixes(bucket, raw string) ([]string, error) {
	p, apiError := parsePolicy(bucket, []byte(raw))
	if apiError != nil {
		return nil, errors.New(apiError.Message)
	}
	var out []string
	for _, st := range p.Statement {
		if !matchesAny(st.Action, actionGetObject, false) {
			continue
		}
		for _, r := range st.Resource {
			prefix, ok := strings.CutPrefix(r, arnPrefix+bucket+"/")
			if ok && !slices.Contains(out, strings.TrimSuffix(prefix, "*")) {
				out = append(out, strings.TrimSuffix(prefix, "*"))
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// PublicPolicy is the policy `mc anonymous set download` makes for these
// prefixes, so mc and `teles3 public` / `megas3 public` read each other's changes. No prefixes
// means no policy: it returns "".
func PublicPolicy(bucket string, prefixes []string) string {
	if len(prefixes) == 0 {
		return ""
	}
	everyone := principal{everyone: true}
	bucketARN := arnPrefix + bucket
	listing := func(cond map[string]map[string]stringList) statement {
		return statement{Effect: "Allow", Principal: everyone, Action: stringList{actionListBucket}, Resource: stringList{bucketARN}, Condition: cond}
	}
	get := statement{Effect: "Allow", Principal: everyone, Action: stringList{actionGetObject}}
	statements := []statement{{Effect: "Allow", Principal: everyone, Action: stringList{actionGetLocation}, Resource: stringList{bucketARN}}}
	if slices.Contains(prefixes, "") {
		get.Resource = stringList{bucketARN + "/*"}
		statements = append(statements, listing(nil))
	} else {
		var exact, like stringList
		for _, p := range prefixes {
			get.Resource = append(get.Resource, bucketARN+"/"+p+"*")
			exact = append(exact, p)
			like = append(like, p+"*")
		}
		// Older mc releases recognize a public prefix by StringEquals, newer
		// ones by StringLike: both are written so either shows it.
		statements = append(statements,
			listing(map[string]map[string]stringList{"StringEquals": {"s3:prefix": exact}}),
			listing(map[string]map[string]stringList{"StringLike": {"s3:prefix": like}}))
	}
	doc := bucketPolicy{Version: "2012-10-17", Statement: append(statements, get)}
	b, err := json.Marshal(doc)
	if err != nil {
		panic(err) // only strings and maps of strings: cannot fail
	}
	return string(b)
}

// PublicRead reports whether a stored policy lets anyone read the object,
// by the same rules anonymous requests are judged by.
func PublicRead(bucket, key, raw string) bool {
	p, apiError := parsePolicy(bucket, []byte(raw))
	return apiError == nil && p.allows(actionGetObject, arnPrefix+bucket+"/"+key, "")
}
