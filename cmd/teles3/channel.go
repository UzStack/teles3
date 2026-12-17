package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"teles3/internal/meta"
	"teles3/internal/s3api"
)

// Commands typed in the storage channel, in the style of mc. A command that
// replies to a file message works on that file; otherwise paths are written
// as bucket/key. Answers are Telegram HTML.

const (
	maxListLines   = 40
	defaultShare   = 7 * 24 * time.Hour
	listPage       = 1000
	captionMetaKey = "x-amz-meta-caption" // the caption is right above the answer: not repeated
)

type channelCommands struct {
	cfg   config
	store *meta.Store
}

// call is one command: its words after the name, and the replied message.
type call struct {
	args    []string
	flags   map[string]bool
	replyTo int
}

type commandFunc func(c *channelCommands, ctx context.Context, in call) (string, error)

var commands map[string]commandFunc

func init() {
	commands = map[string]commandFunc{
		"help":      (*channelCommands).help,
		"stat":      (*channelCommands).stat,
		"ls":        (*channelCommands).ls,
		"du":        (*channelCommands).du,
		"share":     (*channelCommands).share,
		"cp":        (*channelCommands).cp,
		"mv":        (*channelCommands).mv,
		"rm":        (*channelCommands).rm,
		"mb":        (*channelCommands).mb,
		"rb":        (*channelCommands).rb,
		"anonymous": (*channelCommands).anonymous,
		"public":    (*channelCommands).public,
		"private":   (*channelCommands).private,
	}
}

// run answers a channel message; ok is false for text that is not a command.
func (c *channelCommands) run(ctx context.Context, text string, replyTo int) (string, bool) {
	words, err := splitArgs(text)
	if err != nil || len(words) == 0 {
		return "", false
	}
	name := strings.ToLower(strings.TrimPrefix(words[0], "/"))
	name, _, _ = strings.Cut(name, "@") // "/ls@bot" style
	fn, ok := commands[name]
	if !ok {
		return "", false
	}
	in := call{flags: map[string]bool{}, replyTo: replyTo}
	for _, w := range words[1:] {
		switch w {
		case "-r", "--recursive":
			in.flags["r"] = true
		case "--force", "-f":
			in.flags["force"] = true
		default:
			in.args = append(in.args, w)
		}
	}
	answer, err := fn(c, ctx, in)
	if err != nil {
		return "❌ " + esc(err.Error()), true
	}
	return answer, true
}

// splitArgs splits like a shell: quotes keep spaces in a key.
func splitArgs(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	var quote rune
	inWord := false
	for _, r := range s {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			cur.WriteRune(r)
		case r == '"' || r == '\'':
			quote, inWord = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, errors.New("qo'shtirnoq yopilmagan")
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out, nil
}

// --- formatting ---

func esc(s string) string { return html.EscapeString(s) }

func code(s string) string { return "<code>" + esc(s) + "</code>" }

func link(u string) string { return `<a href="` + esc(u) + `">` + esc(u) + "</a>" }

// digits writes 2856469468 as "2 856 469 468".
func digits(n int64) string {
	s := strconv.FormatInt(n, 10)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func when(t time.Time) string { return t.Local().Format("02.01.2006 15:04") }

func objectPath(bucket, key string) string { return bucket + "/" + key }

// --- targets ---

// parsePath splits "bucket/key"; a leading slash is allowed.
func parsePath(p string) (bucket, key string, err error) {
	bucket, key, _ = strings.Cut(strings.TrimPrefix(p, "/"), "/")
	if !s3api.ValidBucketName(bucket) {
		return "", "", fmt.Errorf("%q — bucket/yo'l ko'rinishida yozing", p)
	}
	return bucket, key, nil
}

// replied is the object of the replied file message: its own one, not
// copies that share the message for a moment after cp.
func (c *channelCommands) replied(ctx context.Context, in call) ([]meta.Object, error) {
	if in.replyTo == 0 {
		return nil, errors.New("faylga reply qiling yoki yo'lini yozing")
	}
	objs, err := c.store.ObjectsByMessage(ctx, in.replyTo)
	if err != nil {
		return nil, err
	}
	if len(objs) == 0 {
		return nil, errors.New("reply qilingan xabar S3'dagi fayl emas")
	}
	return objs[:1], nil
}

// keysUnder lists every key with the prefix.
func (c *channelCommands) keysUnder(ctx context.Context, bucket, prefix string) ([]meta.ObjectInfo, error) {
	var out []meta.ObjectInfo
	start := ""
	for {
		page, err := c.store.ListObjects(ctx, bucket, prefix, start, false, listPage)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < listPage {
			return out, nil
		}
		start = page[len(page)-1].Key
	}
}

func (c *channelCommands) getObject(ctx context.Context, bucket, key string) (meta.Object, error) {
	obj, err := c.store.GetObject(ctx, bucket, key)
	switch {
	case errors.Is(err, meta.ErrNotFound):
		return obj, fmt.Errorf("%s topilmadi", objectPath(bucket, key))
	case errors.Is(err, meta.ErrNoSuchBucket):
		return obj, fmt.Errorf("%s bucketi yo'q", bucket)
	}
	return obj, err
}

// --- commands ---

func (c *channelCommands) help(context.Context, call) (string, error) {
	return `<b>📖 TeleS3 buyruqlari</b>
Faylga <b>reply</b> qilib yozsangiz, buyruq o'sha faylga qo'llanadi. Aks holda yo'lni yozing: <code>bucket/papka/fayl</code>

<b>Ko'rish</b>
<code>stat</code> — fayl ma'lumotlari
<code>ls inbox/</code> — ro'yxat
<code>du anime/</code> — hajm va soni

<b>Havola</b>
<code>share download 24h</code> — vaqtinchalik havola (sukut: 7 kun)
<code>share upload tgtest/yangi.mp4</code> — yuklash havolasi (PUT)

<b>Ochiq qilish</b>
<code>public</code> / <code>private</code> — faylni ochish / yopish
<code>public media/videos/</code> — papkani ochish
<code>anonymous list</code> — nimalar ochiq

<b>O'zgartirish</b>
<code>cp media/videos/</code> — alohida nusxa (forward, qayta yuklamasdan)
<code>mv media/videos/</code> — ko'chirish (xabar o'sha-o'sha)
<code>cp -r inbox/eski/ media/arxiv/</code> — papka bilan
<code>rm</code> — o'chirish (Telegram'dagi xabar ham o'chadi)
<code>rm -r --force inbox/eski/</code> — papkani o'chirish
<code>mb media</code> / <code>rb media</code> — bucket yaratish / o'chirish`, nil
}

func (c *channelCommands) stat(ctx context.Context, in call) (string, error) {
	var objs []meta.Object
	if len(in.args) > 0 {
		bucket, key, err := parsePath(in.args[0])
		if err != nil {
			return "", err
		}
		if key == "" || strings.HasSuffix(key, "/") {
			return c.du(ctx, in)
		}
		obj, err := c.getObject(ctx, bucket, key)
		if err != nil {
			return "", err
		}
		objs = []meta.Object{obj}
	} else {
		var err error
		if objs, err = c.replied(ctx, in); err != nil {
			return "", err
		}
	}
	parts := make([]string, 0, len(objs))
	for _, obj := range objs {
		text, err := c.describe(ctx, obj)
		if err != nil {
			return "", err
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n\n"), nil
}

func (c *channelCommands) describe(ctx context.Context, obj meta.Object) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "📄 <b>%s</b>\n", esc(path.Base(obj.Key)))
	contentType := obj.Headers["Content-Type"]
	if contentType == "" {
		contentType = "binary/octet-stream"
	}
	b.WriteString("<blockquote>")
	fmt.Fprintf(&b, "📦 Joyi: %s\n", code(objectPath(obj.Bucket, obj.Key)))
	fmt.Fprintf(&b, "⚖️ Hajmi: <b>%s</b> (%s bayt)\n", humanBytes(obj.Size), digits(obj.Size))
	fmt.Fprintf(&b, "🗂 Turi: %s\n", esc(contentType))
	fmt.Fprintf(&b, "🕒 Sana: %s\n", when(obj.ModifiedAt))
	fmt.Fprintf(&b, "🔖 ETag: %s", code(obj.ETag))
	if len(obj.Blobs) > 1 {
		fmt.Fprintf(&b, "\n🧩 Bo'laklar: %d ta", len(obj.Blobs))
	}
	b.WriteString("</blockquote>")

	var extra []string
	for name, v := range obj.Headers {
		switch {
		case name == captionMetaKey, name == "Content-Type", strings.HasPrefix(name, "teles3-"):
		case strings.HasPrefix(name, "x-amz-meta-"):
			extra = append(extra, "• "+esc(strings.TrimPrefix(name, "x-amz-meta-"))+": "+code(v))
		default:
			extra = append(extra, "• "+esc(name)+": "+code(v))
		}
	}
	for k, v := range obj.Tags {
		extra = append(extra, "• 🏷 "+esc(k)+": "+code(v))
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		b.WriteString("\n<b>Metadata</b>\n" + strings.Join(extra, "\n"))
	}

	public, err := isPublic(ctx, c.store, obj.Bucket, obj.Key)
	if err != nil {
		return "", err
	}
	if public {
		b.WriteString("\n\n🌐 <b>Ochiq havola</b>\n" + link(objectURL(c.cfg, obj.Bucket, obj.Key)))
	} else {
		b.WriteString("\n\n🔒 Yopiq. Havola: <code>share download</code> · ochish: <code>public</code>")
	}
	return b.String(), nil
}

func (c *channelCommands) ls(ctx context.Context, in call) (string, error) {
	if len(in.args) == 0 {
		stats, err := c.store.Stats(ctx)
		if err != nil {
			return "", err
		}
		if len(stats.Buckets) == 0 {
			return "🪣 Bucket yo'q. Yaratish: <code>mb nom</code>", nil
		}
		var b strings.Builder
		b.WriteString("🪣 <b>Bucketlar</b>\n")
		for _, s := range stats.Buckets {
			fmt.Fprintf(&b, "\n%s — %d ta, %s", code(s.Name+"/"), s.Objects, humanBytes(s.Bytes))
		}
		return b.String(), nil
	}
	bucket, prefix, err := parsePath(in.args[0])
	if err != nil {
		return "", err
	}
	if _, err := c.store.GetBucket(ctx, bucket); err != nil {
		return "", fmt.Errorf("%s bucketi yo'q", bucket)
	}
	keys, err := c.keysUnder(ctx, bucket, prefix)
	if err != nil {
		return "", err
	}
	type folder struct {
		count int
		size  int64
	}
	folders := map[string]*folder{}
	var files []meta.ObjectInfo
	for _, k := range keys {
		rest := strings.TrimPrefix(k.Key, prefix)
		if dir, _, ok := strings.Cut(rest, "/"); ok {
			f := folders[dir]
			if f == nil {
				f = &folder{}
				folders[dir] = f
			}
			f.count++
			f.size += k.Size
			continue
		}
		files = append(files, k)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "📂 <b>%s</b>\n", esc(objectPath(bucket, prefix)))
	if len(keys) == 0 {
		b.WriteString("\nBo'sh.")
		return b.String(), nil
	}
	names := make([]string, 0, len(folders))
	for n := range folders {
		names = append(names, n)
	}
	sort.Strings(names)
	lines := 0
	for _, n := range names {
		if lines == maxListLines {
			break
		}
		fmt.Fprintf(&b, "\n📁 %s — %d ta, %s", code(n+"/"), folders[n].count, humanBytes(folders[n].size))
		lines++
	}
	for _, f := range files {
		if lines == maxListLines {
			break
		}
		fmt.Fprintf(&b, "\n📄 %s — %s", code(strings.TrimPrefix(f.Key, prefix)), humanBytes(f.Size))
		lines++
	}
	if hidden := len(names) + len(files) - lines; hidden > 0 {
		fmt.Fprintf(&b, "\n\n… yana %d ta. Aniqroq yo'l yozing: <code>ls %s</code>", hidden, esc(objectPath(bucket, prefix)+"papka/"))
	}
	return b.String(), nil
}

func (c *channelCommands) du(ctx context.Context, in call) (string, error) {
	if len(in.args) == 0 {
		stats, err := c.store.Stats(ctx)
		if err != nil {
			return "", err
		}
		var count, size int64
		for _, s := range stats.Buckets {
			count += s.Objects
			size += s.Bytes
		}
		return fmt.Sprintf("📊 <b>Jami</b>\n<blockquote>%d ta bucket\n%s ta fayl\n<b>%s</b> (%s bayt)</blockquote>",
			len(stats.Buckets), digits(count), humanBytes(size), digits(size)), nil
	}
	bucket, prefix, err := parsePath(in.args[0])
	if err != nil {
		return "", err
	}
	keys, err := c.keysUnder(ctx, bucket, prefix)
	if err != nil {
		return "", err
	}
	var size int64
	for _, k := range keys {
		size += k.Size
	}
	return fmt.Sprintf("📊 <b>%s</b>\n<blockquote>%s ta fayl\n<b>%s</b> (%s bayt)</blockquote>",
		esc(objectPath(bucket, prefix)), digits(int64(len(keys))), humanBytes(size), digits(size)), nil
}

// parseExpiry reads "30m", "24h" or "7d".
func parseExpiry(s string) (time.Duration, bool) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		return time.Duration(n) * 24 * time.Hour, err == nil && n > 0
	}
	d, err := time.ParseDuration(s)
	return d, err == nil && d > 0
}

func (c *channelCommands) share(ctx context.Context, in call) (string, error) {
	mode := "download"
	if len(in.args) > 0 && (in.args[0] == "download" || in.args[0] == "upload") {
		mode, in.args = in.args[0], in.args[1:]
	}
	expires := defaultShare
	var paths []string
	for _, a := range in.args {
		if d, ok := parseExpiry(a); ok {
			expires = d
			continue
		}
		paths = append(paths, a)
	}
	if expires > defaultShare {
		return "", errors.New("havola ko'pi bilan 7 kun amal qiladi (7d)")
	}
	var targets [][2]string
	if len(paths) > 0 {
		bucket, key, err := parsePath(paths[0])
		if err != nil {
			return "", err
		}
		if key == "" || strings.HasSuffix(key, "/") {
			return "", errors.New("havola bitta fayl uchun: bucket/yo'l/fayl yozing")
		}
		targets = append(targets, [2]string{bucket, key})
	} else if mode == "download" {
		objs, err := c.replied(ctx, in)
		if err != nil {
			return "", err
		}
		for _, o := range objs {
			targets = append(targets, [2]string{o.Bucket, o.Key})
		}
	} else {
		return "", errors.New("qayerga yuklanishini yozing: share upload bucket/yo'l/fayl")
	}

	creds := s3api.Credentials{AccessKey: c.cfg.AccessKey, SecretKey: c.cfg.SecretKey}
	method := http.MethodGet
	if mode == "upload" {
		method = http.MethodPut
	}
	var b strings.Builder
	for i, t := range targets {
		if mode == "download" {
			if _, err := c.getObject(ctx, t[0], t[1]); err != nil {
				return "", err
			}
		}
		u, err := s3api.Presign(creds, c.cfg.Region, c.cfg.endpoint(), method, t[0], t[1], expires, time.Now())
		if err != nil {
			return "", err
		}
		if i > 0 {
			b.WriteString("\n\n")
		}
		until := when(time.Now().Add(expires))
		if mode == "upload" {
			fmt.Fprintf(&b, "⬆️ <b>Yuklash havolasi</b> — %s\n<blockquote>⏳ Muddati: %s gacha</blockquote>\n%s\n\n%s",
				code(objectPath(t[0], t[1])), until, link(u), code(fmt.Sprintf("curl -T fayl %q", u)))
		} else {
			fmt.Fprintf(&b, "🔗 <b>%s</b>\n<blockquote>📦 Joyi: %s\n⏳ Muddati: %s gacha</blockquote>\n%s",
				esc(path.Base(t[1])), code(objectPath(t[0], t[1])), until, link(u))
		}
	}
	return b.String(), nil
}

// copyPlan pairs sources with destinations, as mc does: a destination
// ending in "/" (or with -r) is a folder the sources go into.
func (c *channelCommands) copyPlan(ctx context.Context, in call) ([][4]string, error) {
	var srcArgs []string
	var dst string
	switch {
	case in.replyTo != 0 && len(in.args) == 1:
		dst = in.args[0]
	case len(in.args) >= 2:
		srcArgs, dst = in.args[:len(in.args)-1], in.args[len(in.args)-1]
	default:
		return nil, errors.New("faylga reply qilib manzilni yozing, yoki manba va manzilni yozing")
	}
	dstBucket, dstKey, err := parsePath(dst)
	if err != nil {
		return nil, err
	}
	intoFolder := dstKey == "" || strings.HasSuffix(dstKey, "/") || in.flags["r"]
	if intoFolder && dstKey != "" && !strings.HasSuffix(dstKey, "/") {
		dstKey += "/"
	}

	var plan [][4]string
	add := func(bucket, key, rel string) {
		target := dstKey
		if intoFolder {
			target += rel
		}
		plan = append(plan, [4]string{bucket, key, dstBucket, target})
	}
	if len(srcArgs) == 0 {
		objs, err := c.replied(ctx, in)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			add(o.Bucket, o.Key, path.Base(o.Key))
		}
	}
	for _, s := range srcArgs {
		bucket, key, err := parsePath(s)
		if err != nil {
			return nil, err
		}
		if key == "" || strings.HasSuffix(key, "/") {
			if !in.flags["r"] {
				return nil, fmt.Errorf("%s papka: -r qo'shing", s)
			}
			keys, err := c.keysUnder(ctx, bucket, key)
			if err != nil {
				return nil, err
			}
			for _, k := range keys {
				add(bucket, k.Key, strings.TrimPrefix(k.Key, key))
			}
			continue
		}
		add(bucket, key, path.Base(key))
	}
	if len(plan) == 0 {
		return nil, errors.New("nusxalanadigan fayl yo'q")
	}
	if len(plan) > 1 && !intoFolder {
		return nil, errors.New("bir nechta fayl papkaga ko'chadi: manzil oxiriga / qo'ying")
	}
	seen := map[string]string{}
	for _, p := range plan {
		dst, src := objectPath(p[2], p[3]), objectPath(p[0], p[1])
		if other, dup := seen[dst]; dup {
			return nil, fmt.Errorf("%s va %s bitta joyga tushadi: %s", other, src, dst)
		}
		seen[dst] = src
	}
	return plan, nil
}

func (c *channelCommands) cp(ctx context.Context, in call) (string, error) {
	return c.copyMove(ctx, in, false)
}
func (c *channelCommands) mv(ctx context.Context, in call) (string, error) {
	return c.copyMove(ctx, in, true)
}

func (c *channelCommands) copyMove(ctx context.Context, in call, move bool) (string, error) {
	plan, err := c.copyPlan(ctx, in)
	if err != nil {
		return "", err
	}
	var size int64
	for _, p := range plan {
		if p[0] == p[2] && p[1] == p[3] {
			continue
		}
		obj, err := c.store.CopyObject(ctx, p[0], p[1], p[2], p[3], func(*meta.Object) error { return nil })
		if err != nil {
			if errors.Is(err, meta.ErrNoSuchBucket) {
				return "", fmt.Errorf("%s bucketi yo'q (yaratish: mb %s)", p[2], p[2])
			}
			return "", fmt.Errorf("%s: %w", objectPath(p[0], p[1]), err)
		}
		size += obj.Size
		if move {
			if err := c.store.DeleteObject(ctx, p[0], p[1]); err != nil {
				return "", err
			}
		}
	}
	verb, icon := "Nusxalandi", "📑"
	note := "Bir daqiqada Telegram'da alohida nusxa xabari paydo bo'ladi (forward, qayta yuklanmaydi)."
	if move {
		verb, icon = "Ko'chirildi", "🚚"
		note = "Telegram xabari o'sha-o'sha, faqat S3'dagi joyi o'zgardi."
	}
	if len(plan) == 1 {
		return fmt.Sprintf("%s <b>%s</b>\n%s → %s\n<i>%s</i>",
			icon, verb, code(objectPath(plan[0][0], plan[0][1])), code(objectPath(plan[0][2], plan[0][3])), note), nil
	}
	return fmt.Sprintf("%s <b>%s: %d ta fayl</b> (%s)\n→ %s\n<i>%s</i>",
		icon, verb, len(plan), humanBytes(size), code(objectPath(plan[0][2], path.Dir(plan[0][3])+"/")), note), nil
}

func (c *channelCommands) rm(ctx context.Context, in call) (string, error) {
	var targets [][2]string
	if len(in.args) == 0 {
		objs, err := c.replied(ctx, in)
		if err != nil {
			return "", err
		}
		for _, o := range objs {
			targets = append(targets, [2]string{o.Bucket, o.Key})
		}
	}
	for _, a := range in.args {
		bucket, key, err := parsePath(a)
		if err != nil {
			return "", err
		}
		if key == "" || strings.HasSuffix(key, "/") || in.flags["r"] {
			if !in.flags["r"] || !in.flags["force"] {
				return "", fmt.Errorf("%s ichidagi hamma narsani o'chirish uchun yozing: rm -r --force %s", a, a)
			}
			keys, err := c.keysUnder(ctx, bucket, key)
			if err != nil {
				return "", err
			}
			for _, k := range keys {
				targets = append(targets, [2]string{bucket, k.Key})
			}
			continue
		}
		if _, err := c.getObject(ctx, bucket, key); err != nil {
			return "", err
		}
		targets = append(targets, [2]string{bucket, key})
	}
	if len(targets) == 0 {
		return "", errors.New("o'chiriladigan fayl yo'q")
	}
	for _, t := range targets {
		if err := c.store.DeleteObject(ctx, t[0], t[1]); err != nil {
			return "", err
		}
	}
	if len(targets) == 1 {
		return fmt.Sprintf("🗑 <b>O'chirildi</b>\n%s\n<i>Telegram xabari boshqa joyda ishlatilmasa, bir daqiqada u ham o'chadi.</i>", code(objectPath(targets[0][0], targets[0][1]))), nil
	}
	return fmt.Sprintf("🗑 <b>O'chirildi: %d ta fayl</b>\n<i>Ishlatilmay qolgan Telegram xabarlari bir daqiqada o'chadi.</i>", len(targets)), nil
}

func (c *channelCommands) mb(ctx context.Context, in call) (string, error) {
	if len(in.args) != 1 || !s3api.ValidBucketName(strings.Trim(in.args[0], "/")) {
		return "", errors.New("bucket nomini yozing: mb media (3–63 ta kichik harf, raqam, - va .)")
	}
	name := strings.Trim(in.args[0], "/")
	if err := c.store.CreateBucket(ctx, name); err != nil {
		if errors.Is(err, meta.ErrExists) {
			return "", fmt.Errorf("%s bucketi allaqachon bor", name)
		}
		return "", err
	}
	return "🪣 <b>Bucket yaratildi:</b> " + code(name), nil
}

func (c *channelCommands) rb(ctx context.Context, in call) (string, error) {
	if len(in.args) != 1 {
		return "", errors.New("bucket nomini yozing: rb media")
	}
	name := strings.Trim(in.args[0], "/")
	if in.flags["force"] {
		keys, err := c.keysUnder(ctx, name, "")
		if err != nil {
			return "", err
		}
		for _, k := range keys {
			if err := c.store.DeleteObject(ctx, name, k.Key); err != nil {
				return "", err
			}
		}
	}
	switch err := c.store.DeleteBucket(ctx, name); {
	case errors.Is(err, meta.ErrNotEmpty):
		return "", fmt.Errorf("%s bucketi bo'sh emas: rb --force %s uni barcha fayllari bilan o'chiradi", name, name)
	case errors.Is(err, meta.ErrNoSuchBucket):
		return "", fmt.Errorf("%s bucketi yo'q", name)
	case err != nil:
		return "", err
	}
	return "🗑 <b>Bucket o'chirildi:</b> " + code(name), nil
}

// publicTargets are the bucket and key prefixes a public/private command
// names: the replied files, or the written paths.
func (c *channelCommands) publicTargets(ctx context.Context, in call) ([][2]string, error) {
	if len(in.args) == 0 {
		objs, err := c.replied(ctx, in)
		if err != nil {
			return nil, err
		}
		var out [][2]string
		for _, o := range objs {
			out = append(out, [2]string{o.Bucket, o.Key})
		}
		return out, nil
	}
	var out [][2]string
	for _, a := range in.args {
		bucket, key, err := parsePath(a)
		if err != nil {
			return nil, err
		}
		out = append(out, [2]string{bucket, key})
	}
	return out, nil
}

func (c *channelCommands) public(ctx context.Context, in call) (string, error) {
	targets, err := c.publicTargets(ctx, in)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("🌐 <b>Ochiq qilindi</b>")
	for _, t := range targets {
		prefixes, err := publicPrefixes(ctx, c.store, t[0])
		if err != nil {
			return "", err
		}
		if !slices.Contains(prefixes, t[1]) {
			if err := setPublic(ctx, c.store, t[0], append(prefixes, t[1])); err != nil {
				return "", err
			}
		}
		u := publicURL(c.cfg, t[0], t[1])
		if t[1] != "" && !strings.HasSuffix(t[1], "/") {
			u = objectURL(c.cfg, t[0], t[1])
		}
		b.WriteString("\n" + link(u))
	}
	b.WriteString("\n<i>Kalitsiz, muddatsiz o'qiladi. Yopish: private</i>")
	return b.String(), nil
}

func (c *channelCommands) private(ctx context.Context, in call) (string, error) {
	targets, err := c.publicTargets(ctx, in)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("🔒 <b>Yopildi</b>")
	for _, t := range targets {
		prefixes, err := publicPrefixes(ctx, c.store, t[0])
		if err != nil {
			return "", err
		}
		line := code(objectPath(t[0], t[1]))
		if slices.Contains(prefixes, t[1]) {
			prefixes = slices.DeleteFunc(prefixes, func(p string) bool { return p == t[1] })
			if err := setPublic(ctx, c.store, t[0], prefixes); err != nil {
				return "", err
			}
		} else {
			line += " — ochiq emas edi"
		}
		// A folder (or the bucket) may still open it.
		for _, p := range prefixes {
			if strings.HasPrefix(t[1], p) {
				line = code(objectPath(t[0], t[1])) + " — ochiq qoladi, chunki " + code(objectPath(t[0], p)) +
					" ochiq: <code>private " + esc(objectPath(t[0], p)) + "</code>"
				break
			}
		}
		b.WriteString("\n" + line)
	}
	return b.String(), nil
}

// anonymous follows mc: anonymous set download|none [path], anonymous get|list [bucket].
func (c *channelCommands) anonymous(ctx context.Context, in call) (string, error) {
	if len(in.args) == 0 {
		return "", errors.New("anonymous set download|none [yo'l] yoki anonymous list")
	}
	switch in.args[0] {
	case "set":
		if len(in.args) < 2 {
			return "", errors.New("anonymous set download|none [yo'l]")
		}
		rest := call{args: in.args[2:], flags: in.flags, replyTo: in.replyTo}
		switch in.args[1] {
		case "download":
			return c.public(ctx, rest)
		case "none", "private":
			return c.private(ctx, rest)
		}
		return "", errors.New("faqat download va none: anonim yozishga ruxsat berilmaydi")
	case "list", "get", "ls":
		return c.listPublic(ctx, in.args[1:])
	}
	return "", fmt.Errorf("noma'lum: anonymous %s", in.args[0])
}

func (c *channelCommands) listPublic(ctx context.Context, args []string) (string, error) {
	policies, err := c.store.BucketPolicies(ctx)
	if err != nil {
		return "", err
	}
	buckets := make([]string, 0, len(policies))
	for b := range policies {
		if len(args) == 0 || strings.Trim(args[0], "/") == b {
			buckets = append(buckets, b)
		}
	}
	sort.Strings(buckets)
	var b strings.Builder
	b.WriteString("🌐 <b>Ochiq joylar</b>")
	n := 0
	for _, bucket := range buckets {
		prefixes, err := s3api.PublicPrefixes(bucket, policies[bucket])
		if err != nil {
			continue
		}
		for _, p := range prefixes {
			b.WriteString("\n" + link(publicURL(c.cfg, bucket, p)))
			n++
		}
	}
	if n == 0 {
		return "🔒 Hech narsa ochiq emas. Ochish: faylga reply qilib <code>public</code>", nil
	}
	return b.String(), nil
}
