package telegram

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestNumberedKeys(t *testing.T) {
	keys := numberedKeys("kino.mp4")
	if keys(1) != "kino.mp4" || keys(2) != "kino (2).mp4" {
		t.Fatalf("got %q %q", keys(1), keys(2))
	}
	if got := numberedKeys("README")(3); got != "README (3)" {
		t.Fatalf("got %q", got)
	}
}

func docMessage(id int, name, mimeType string) *tg.Message {
	doc := &tg.Document{ID: 42, AccessHash: 1, Size: 1000, MimeType: mimeType}
	if name != "" {
		doc.Attributes = []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: name}}
	}
	return &tg.Message{ID: id, Media: &tg.MessageMediaDocument{Document: doc}}
}

func TestPostedFile(t *testing.T) {
	f, ok := postedFile(docMessage(5, "a/b.mp4", "video/mp4"))
	if !ok || f.name != "a_b.mp4" || f.contentType != "video/mp4" || f.size != 1000 || !f.ref.Imported || f.ref.MsgID != 5 {
		t.Fatalf("document: %+v %v", f, ok)
	}
	if f, ok := postedFile(docMessage(6, "", "")); !ok || f.name != "file_6" || f.contentType != fallbackType {
		t.Fatalf("unnamed document: %+v %v", f, ok)
	}
	for _, own := range []string{"blob-0011aabb.bin", "teles3-meta-20261217-120000.db"} {
		if _, ok := postedFile(docMessage(7, own, "application/octet-stream")); ok {
			t.Fatalf("own file %s imported", own)
		}
	}
	if _, ok := postedFile(&tg.Message{ID: 8, Message: "text only"}); ok {
		t.Fatal("text message imported")
	}

	photo := &tg.Photo{ID: 9, Sizes: []tg.PhotoSizeClass{
		&tg.PhotoStrippedSize{Type: "i"},
		&tg.PhotoSize{Type: "m", Size: 300},
		&tg.PhotoSizeProgressive{Type: "y", Sizes: []int{1000, 5000, 9000}},
	}}
	f, ok = postedFile(&tg.Message{ID: 10, Media: &tg.MessageMediaPhoto{Photo: photo}})
	if !ok || f.name != "photo_10.jpg" || f.size != 9000 || f.ref.PhotoSize != "y" {
		t.Fatalf("photo: %+v %v", f, ok)
	}
	if _, ok := f.ref.location().(*tg.InputPhotoFileLocation); !ok {
		t.Fatal("photo ref must read through a photo location")
	}
}

func TestCommandText(t *testing.T) {
	reply := &tg.MessageReplyHeader{ReplyToMsgID: 42}
	if text, to, ok := commandText(&tg.Message{Message: "stat", ReplyTo: reply}); !ok || to != 42 || text != "stat" {
		t.Fatalf("reply command: %q %d %v", text, to, ok)
	}
	if _, to, ok := commandText(&tg.Message{Message: "ls inbox/"}); !ok || to != 0 {
		t.Fatal("plain command not passed on")
	}
	if _, _, ok := commandText(&tg.Message{Message: "stat", Media: &tg.MessageMediaDocument{}}); ok {
		t.Fatal("a file captioned stat is not a command")
	}
	if _, _, ok := commandText(&tg.Message{Message: "  "}); ok {
		t.Fatal("blank text passed on")
	}
}

func TestStyledText(t *testing.T) {
	text, entities := styledText("<b>📄 inbox/a.mp4</b>\nHajmi: <code>1 KiB</code>")
	if text != "📄 inbox/a.mp4\nHajmi: 1 KiB" || len(entities) != 2 {
		t.Fatalf("got %q with %d entities", text, len(entities))
	}
	if text, entities := styledText("<b>unclosed"); text == "" || entities != nil && len(entities) > 1 {
		t.Fatalf("broken html: %q %v", text, entities)
	}
}

func TestStyledTextKeepsEscapes(t *testing.T) {
	text, _ := styledText(`<b>o&#39;zbek &amp; &lt;a&gt;</b> <code>curl -T f &#34;https://x.uz/?a=1&amp;b=2&#34;</code>`)
	if text != `o'zbek & <a> curl -T f "https://x.uz/?a=1&b=2"` {
		t.Fatalf("got %q", text)
	}
}
