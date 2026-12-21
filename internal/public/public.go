// Package public opens places of a bucket for anonymous reading: the
// `public` command both tools share.
package public

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"teles3/internal/meta"
	"teles3/internal/s3api"
	ui "teles3/internal/termui"
)

// Summary says in a few words what a bucket policy opens.
func Summary(bucket, raw string) string {
	if raw == "" {
		return "-"
	}
	prefixes, err := s3api.PublicPrefixes(bucket, raw)
	switch {
	case err != nil:
		return "?"
	case slices.Contains(prefixes, ""):
		return "hammasi"
	case len(prefixes) == 1 && len(prefixes[0]) <= 30:
		return prefixes[0]
	}
	return fmt.Sprintf("%d ta joy", len(prefixes))
}

// Run is the `<tool> public` command: ls, add or rm a public place.
func Run(ctx context.Context, store *meta.Store, tool, endpoint string, args []string) error {
	if len(args) == 0 {
		args = []string{"ls"}
	}
	switch args[0] {
	case "ls", "list":
		return list(ctx, store, tool, endpoint)
	case "add", "rm", "remove":
	default:
		return errors.New("foydalanish: " + tool + " public [ls | add bucket[/yo'l] | rm bucket[/yo'l]]")
	}
	if len(args) != 2 {
		return fmt.Errorf("foydalanish: %s public %s bucket[/papka/ | /fayl]", tool, args[0])
	}
	bucket, prefix, _ := strings.Cut(strings.TrimPrefix(args[1], "/"), "/")
	if !s3api.ValidBucketName(bucket) {
		return fmt.Errorf("%q bucket nomi emas", bucket)
	}
	current, err := Prefixes(ctx, store, bucket)
	if err != nil {
		return err
	}
	if args[0] == "add" {
		if slices.Contains(current, prefix) {
			ui.OK("Allaqachon ochiq: %s", URL(endpoint, bucket, prefix))
			return nil
		}
		if err := Set(ctx, store, bucket, append(current, prefix)); err != nil {
			return err
		}
		ui.OK("Ochiq qilindi, havolasiz ham o'qiladi: %s", URL(endpoint, bucket, prefix))
		return nil
	}
	if !slices.Contains(current, prefix) {
		return fmt.Errorf("%s alohida ochiq emas; bu bucketda ochiqlari: %v", args[1], current)
	}
	if err := Set(ctx, store, bucket, slices.DeleteFunc(current, func(p string) bool { return p == prefix })); err != nil {
		return err
	}
	ui.OK("Yopildi: %s", args[1])
	return nil
}

// Prefixes lists the public places of a bucket.
func Prefixes(ctx context.Context, store *meta.Store, bucket string) ([]string, error) {
	raw, err := store.BucketPolicy(ctx, bucket)
	if errors.Is(err, meta.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s3api.PublicPrefixes(bucket, raw)
}

// Set makes exactly these places of a bucket public; none removes the policy.
func Set(ctx context.Context, store *meta.Store, bucket string, prefixes []string) error {
	policy := s3api.PublicPolicy(bucket, prefixes)
	if policy == "" {
		return store.DeleteBucketPolicy(ctx, bucket)
	}
	if err := store.SetBucketPolicy(ctx, bucket, policy); err != nil {
		if errors.Is(err, meta.ErrNoSuchBucket) {
			return fmt.Errorf("%s degan bucket yo'q", bucket)
		}
		return err
	}
	return nil
}

// listPublic shows every public place with its link; names prints only
// bucket/path lines.
func list(ctx context.Context, store *meta.Store, tool, endpoint string) error {
	policies, err := store.BucketPolicies(ctx)
	if err != nil {
		return err
	}
	if len(policies) == 0 {
		ui.Hint("Hech narsa ochiq emas. Ochish", tool+" public add bucket/papka/")
		return nil
	}
	buckets := make([]string, 0, len(policies))
	for b := range policies {
		buckets = append(buckets, b)
	}
	slices.Sort(buckets)
	t := ui.NewTable("Ochiq joy", "Havola")
	for _, b := range buckets {
		prefixes, err := s3api.PublicPrefixes(b, policies[b])
		if err != nil {
			t.Row(b, "qoida noto'g'ri: "+err.Error())
			continue
		}
		for _, p := range prefixes {
			t.Row(b+"/"+p, URL(endpoint, b, p))
		}
	}
	ui.Print(t.Render())
	return nil
}

// URL is the link of a public place; folders end in *.
func URL(endpoint, bucket, prefix string) string {
	u := endpoint + "/" + bucket + "/" + prefix
	if prefix == "" || strings.HasSuffix(prefix, "/") {
		u += "*"
	}
	return u
}
