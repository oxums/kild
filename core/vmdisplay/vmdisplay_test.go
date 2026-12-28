package vmdisplay

import (
	"testing"
)

func link(magic string, kind, number byte, session uint32) []byte {
	b := append([]byte(magic), make([]byte, 18)...)
	b[16], b[20], b[21] = byte(session), kind, number
	return b
}

// Only the picture, the keyboard with the mouse and the pointer come through.
func TestChannelOf(t *testing.T) {
	for _, kind := range []byte{1, 2, 3, 4} {
		session := uint32(7)
		if kind == channelMain {
			session = 0
		}
		if got, err := channelOf(link("REDQ", kind, 0, session)); err != nil || got != kind {
			t.Errorf("channel %d: %d, %v", kind, got, err)
		}
	}
	for name, b := range map[string][]byte{
		"playback": link("REDQ", 5, 0, 7), "record": link("REDQ", 6, 0, 7), "smart card": link("REDQ", 8, 0, 7), "usb": link("REDQ", 9, 0, 7), "port": link("REDQ", 10, 0, 7), "webdav": link("REDQ", 11, 0, 7),
		"none": link("REDQ", 0, 0, 7), "a second screen": link("REDQ", 2, 1, 7), "not SPICE": link("GET ", 1, 0, 0), "a picture without a session": link("REDQ", 2, 0, 0), "a main one that joins another": link("REDQ", 1, 0, 7),
	} {
		if _, err := channelOf(b); err == nil {
			t.Errorf("%s came through", name)
		}
	}
	if len(link("REDQ", 1, 0, 0)) != linkSize {
		t.Error("the size of a link message")
	}
}
