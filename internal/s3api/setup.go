package s3api

import (
	"crypto/rand"
	"errors"
	"net/url"
	"strings"
)

// NewCredentials makes a fresh random key pair for a new install.
func NewCredentials() Credentials {
	return Credentials{AccessKey: rand.Text()[:20], SecretKey: rand.Text() + rand.Text()}
}

// ValidEndpoint checks a public base URL: http(s), a host, no path.
func ValidEndpoint(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return errors.New("https://s3.example.uz ko'rinishida, yo'lsiz yozing")
	}
	return nil
}
