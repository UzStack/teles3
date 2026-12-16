package s3api

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Presign returns a SigV4 presigned path-style URL, e.g. a link a video
// player can open directly. Nothing is fetched until the link is used.
func Presign(creds Credentials, region, endpoint, method, bucket, key string, expires time.Duration, now time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid endpoint %q", endpoint)
	}
	if expires <= 0 || expires > maxPresignExpiry {
		return "", fmt.Errorf("expiry must be between 1s and 7 days")
	}
	amzDate := now.UTC().Format(amzDateFormat)
	scope := credentialScope{accessKey: creds.AccessKey, date: amzDate[:8], region: region, service: "s3"}
	path := strings.TrimRight(u.EscapedPath(), "/") + "/" + uriEncode(bucket, true) + "/" + uriEncode(key, false)

	q := url.Values{}
	q.Set("X-Amz-Algorithm", sigAlgorithm)
	q.Set("X-Amz-Credential", creds.AccessKey+"/"+scope.String())
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", strconv.Itoa(int(expires/time.Second)))
	q.Set("X-Amz-SignedHeaders", "host")
	query := canonicalQuery(q, true)

	canonical := method + "\n" + path + "\n" + query + "\nhost:" + u.Host + "\n\nhost\n" + unsignedPayload
	sig := signature(signingKey(creds.SecretKey, scope), stringToSign(amzDate, scope.String(), canonical))
	return u.Scheme + "://" + u.Host + path + "?" + query + "&X-Amz-Signature=" + sig, nil
}
