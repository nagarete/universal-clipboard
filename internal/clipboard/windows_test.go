//go:build windows

package clipboard

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

// These tests use the real clipboard and restore its text afterwards.
func keepClipboard(t *testing.T) *windowsBackend {
	t.Helper()
	b, err := New(Options{PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	saved, _ := b.Read(context.Background())
	t.Cleanup(func() {
		if saved != nil {
			b.Write(context.Background(), saved)
		}
	})
	return b.(*windowsBackend)
}

func utf16Bytes(s string) []byte {
	units := append(utf16.Encode([]rune(s)), 0)
	data := make([]byte, 2*len(units))
	for i, u := range units {
		binary.LittleEndian.PutUint16(data[2*i:], u)
	}
	return data
}

// copyAs sets the clipboard the way another application would.
func copyAs(t *testing.T, text string, formats map[uintptr][]byte) {
	t.Helper()
	err := withClipboard(context.Background(), func() error {
		procEmptyClipboard.Call()
		if err := setData(cfUnicodeText, utf16Bytes(text)); err != nil {
			return err
		}
		for format, data := range formats {
			if err := setData(format, data); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWindowsTextUsesCRLF(t *testing.T) {
	b := keepClipboard(t)
	ctx := context.Background()
	want := "line one\nüñí 😀\r\nline three"
	if err := b.Write(ctx, &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte(want)}); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	withClipboard(ctx, func() error {
		raw, _ = getData(cfUnicodeText, 1<<20)
		return nil
	})
	// The allocation can be padded past the terminator.
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(raw[2*i:])
	}
	if got := windows.UTF16ToString(units); got != "line one\r\nüñí 😀\r\nline three" {
		t.Fatalf("clipboard has %q, want CRLF line breaks", got)
	}
	item, err := b.Read(ctx)
	if err != nil || item == nil {
		t.Fatalf("read: %v %v", item, err)
	}
	if got := string(item.Data); got != strings.ReplaceAll(want, "\r\n", "\n") {
		t.Fatalf("read %q", got)
	}
}

func TestWindowsSkipsPrivateText(t *testing.T) {
	b := keepClipboard(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		formats map[uintptr][]byte
		synced  bool
	}{
		"exclude":     {map[uintptr][]byte{excludeFormat(): {0}}, false},
		"no cloud":    {map[uintptr][]byte{cloudFormat(): {0, 0, 0, 0}}, false},
		"cloud":       {map[uintptr][]byte{cloudFormat(): {1, 0, 0, 0}}, true},
		"padded":      {map[uintptr][]byte{cloudFormat(): make([]byte, 128)}, false},
		"public text": {nil, true},
	} {
		copyAs(t, "secret "+name, tc.formats)
		item, err := b.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if (item != nil) != tc.synced {
			t.Errorf("%s: got %v, want synced=%v", name, item, tc.synced)
		}
	}
}

func TestWindowsWatchSkipsOwnWrites(t *testing.T) {
	b := keepClipboard(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, err := b.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Write(ctx, &protocol.ClipboardItem{Kind: protocol.KindText, Data: []byte("from a peer")}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		t.Fatalf("own write came back as %+v", ev.Item)
	case <-time.After(10 * b.opts.PollInterval):
	}
	copyAs(t, "copied on Windows", nil)
	select {
	case ev := <-events:
		if ev.Item == nil || string(ev.Item.Data) != "copied on Windows" {
			t.Fatalf("event %+v", ev.Item)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no clipboard event")
	}
}

// Another application can allocate more than its text needs.
func TestWindowsReadsPaddedText(t *testing.T) {
	b := keepClipboard(t)
	err := withClipboard(context.Background(), func() error {
		procEmptyClipboard.Call()
		return setData(cfUnicodeText, append(utf16Bytes("padded"), make([]byte, 64)...))
	})
	if err != nil {
		t.Fatal(err)
	}
	item, err := b.Read(context.Background())
	if err != nil || item == nil || string(item.Data) != "padded" {
		t.Fatalf("read %v %v", item, err)
	}
}
