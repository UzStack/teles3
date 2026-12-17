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

func TestStatTarget(t *testing.T) {
	reply := &tg.MessageReplyHeader{ReplyToMsgID: 42}
	if id, ok := statTarget(&tg.Message{Message: " Stat ", ReplyTo: reply}); !ok || id != 42 {
		t.Fatalf("stat reply: %d %v", id, ok)
	}
	if _, ok := statTarget(&tg.Message{Message: "/stat", ReplyTo: reply}); !ok {
		t.Fatal("/stat not recognized")
	}
	if _, ok := statTarget(&tg.Message{Message: "stat"}); ok {
		t.Fatal("stat without a reply accepted")
	}
	if _, ok := statTarget(&tg.Message{Message: "statistics", ReplyTo: reply}); ok {
		t.Fatal("other text accepted")
	}
	if _, ok := statTarget(&tg.Message{Message: "stat", ReplyTo: reply, Media: &tg.MessageMediaDocument{}}); ok {
		t.Fatal("a file captioned stat is not a command")
	}
}
