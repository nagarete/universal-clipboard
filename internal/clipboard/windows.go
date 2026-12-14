//go:build windows

package clipboard

import (
	"context"
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/narasaka/universal-clipboard/internal/protocol"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procEmptyClipboard             = user32.NewProc("EmptyClipboard")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procSetClipboardData           = user32.NewProc("SetClipboardData")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	procRegisterClipboardFormat    = user32.NewProc("RegisterClipboardFormatW")
	procGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")

	procGlobalAlloc   = kernel32.NewProc("GlobalAlloc")
	procGlobalFree    = kernel32.NewProc("GlobalFree")
	procGlobalLock    = kernel32.NewProc("GlobalLock")
	procGlobalUnlock  = kernel32.NewProc("GlobalUnlock")
	procGlobalSize    = kernel32.NewProc("GlobalSize")
	procRtlMoveMemory = kernel32.NewProc("RtlMoveMemory")
)

const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002
)

// Password managers mark secrets with the formats that keep them out of
// clipboard history and cloud clipboard. UClip syncs to other devices, so
// it honors both.
var (
	excludeFormat = sync.OnceValue(func() uintptr { return registerFormat("ExcludeClipboardContentFromMonitorProcessing") })
	cloudFormat   = sync.OnceValue(func() uintptr { return registerFormat("CanUploadToCloudClipboard") })
)

func registerFormat(name string) uintptr {
	id, _, _ := procRegisterClipboardFormat.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(name))))
	return id
}

func sequence() uint32 {
	n, _, _ := procGetClipboardSequenceNumber.Call()
	return uint32(n)
}

type windowsBackend struct {
	opts Options

	mu      sync.Mutex
	last    uint32
	written string
}

// New creates the native Win32 clipboard backend.
func New(opts Options) (Backend, error) {
	if err := user32.Load(); err != nil {
		return nil, fmt.Errorf("load user32: %w", err)
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = protocol.DefaultMaxPayloadBytes
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 250 * time.Millisecond
	}
	return &windowsBackend{opts: opts, last: sequence()}, nil
}

func (b *windowsBackend) Name() string {
	return "windows (native Win32)"
}

func (b *windowsBackend) Close() error { return nil }

// Another application can hold the clipboard while it copies. The clipboard
// belongs to the thread that opened it until CloseClipboard.
func withClipboard(ctx context.Context, fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("open clipboard: %w", err)
		}
		ok, _, err := procOpenClipboard.Call(0)
		if ok != 0 {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("open clipboard: %w", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer procCloseClipboard.Call()
	return fn()
}

func available(format uintptr) bool {
	ok, _, _ := procIsClipboardFormatAvailable.Call(format)
	return ok != 0
}

// lockData locks a clipboard format, whose memory stays owned by the
// clipboard. The size can exceed what the copying application allocated.
func lockData(format uintptr) (p, size uintptr, unlock func()) {
	h, _, _ := procGetClipboardData.Call(format)
	if h == 0 {
		return 0, 0, nil
	}
	p, _, _ = procGlobalLock.Call(h)
	if p == 0 {
		return 0, 0, nil
	}
	size, _, _ = procGlobalSize.Call(h)
	return p, size, func() { procGlobalUnlock.Call(h) }
}

// getData copies a clipboard format of at most limit bytes.
func getData(format uintptr, limit int) ([]byte, bool) {
	p, size, unlock := lockData(format)
	if unlock == nil {
		return nil, false
	}
	defer unlock()
	if int(size) > limit {
		return nil, false
	}
	data := make([]byte, size)
	if size > 0 {
		procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&data[0])), p, size)
	}
	return data, true
}

// setData hands a copy of data to the clipboard, which then owns it.
func setData(format uintptr, data []byte) error {
	h, _, err := procGlobalAlloc.Call(gmemMoveable, uintptr(len(data)))
	if h == 0 {
		return fmt.Errorf("GlobalAlloc: %w", err)
	}
	p, _, err := procGlobalLock.Call(h)
	if p == 0 {
		procGlobalFree.Call(h)
		return fmt.Errorf("GlobalLock: %w", err)
	}
	if len(data) > 0 {
		procRtlMoveMemory.Call(p, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))
	}
	procGlobalUnlock.Call(h)
	if ok, _, err := procSetClipboardData.Call(format, h); ok == 0 {
		procGlobalFree.Call(h)
		return fmt.Errorf("SetClipboardData: %w", err)
	}
	return nil
}

func private() bool {
	if id := excludeFormat(); id != 0 && available(id) {
		return true
	}
	id := cloudFormat()
	if id == 0 || !available(id) {
		return false
	}
	p, size, unlock := lockData(id)
	if unlock == nil {
		return false
	}
	defer unlock()
	var allowed uint32
	if size >= 4 {
		procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&allowed)), p, 4)
	}
	return size >= 4 && allowed == 0
}

// Windows text uses CRLF and other devices use LF. Converting both ways
// keeps the hash of a synced item stable, so its echo is suppressed.
func (b *windowsBackend) Read(ctx context.Context) (*protocol.ClipboardItem, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.read(ctx)
}

func (b *windowsBackend) read(ctx context.Context) (*protocol.ClipboardItem, error) {
	seq := sequence()
	var text string
	err := withClipboard(ctx, func() error {
		if private() || !available(cfUnicodeText) {
			return nil
		}
		// Each UTF-8 byte needs at most two UTF-16 code units, as in CRLF.
		data, ok := getData(cfUnicodeText, 4*(b.opts.MaxBytes+1))
		if !ok || len(data) < 2 {
			return nil
		}
		units := make([]uint16, len(data)/2)
		for i := range units {
			units[i] = binary.LittleEndian.Uint16(data[2*i:])
		}
		text = windows.UTF16ToString(units)
		return nil
	})
	if err != nil {
		return nil, err
	}
	b.last = seq
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if text == "" || len(text) > b.opts.MaxBytes {
		return nil, nil
	}
	return &protocol.ClipboardItem{Kind: protocol.KindText, MIMEType: "text/plain;charset=utf-8", Data: []byte(text)}, nil
}

func (b *windowsBackend) Write(ctx context.Context, item *protocol.ClipboardItem) error {
	if item == nil {
		return nil
	}
	if item.Kind != protocol.KindText {
		return fmt.Errorf("unsupported clipboard kind on Windows: %s", item.Kind)
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(item.Data), "\r\n", "\n"), "\n", "\r\n")
	units := append(utf16.Encode([]rune(text)), 0)
	data := make([]byte, 2*len(units))
	for i, u := range units {
		binary.LittleEndian.PutUint16(data[2*i:], u)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	err := withClipboard(ctx, func() error {
		if ok, _, err := procEmptyClipboard.Call(); ok == 0 {
			return fmt.Errorf("EmptyClipboard: %w", err)
		}
		return setData(cfUnicodeText, data)
	})
	// Watch matches this text rather than a sequence number. Another
	// application can copy right after CloseClipboard, and that copy must
	// still sync.
	if err == nil {
		b.written = strings.ReplaceAll(text, "\r\n", "\n")
	}
	return err
}

// next reads a changed clipboard that UClip did not write. Holding mu keeps
// a Write from landing between the read and the own-write check.
func (b *windowsBackend) next(ctx context.Context) *protocol.ClipboardItem {
	b.mu.Lock()
	defer b.mu.Unlock()
	if sequence() == b.last {
		return nil
	}
	// A busy clipboard leaves the sequence unseen, so the next tick retries.
	item, err := b.read(ctx)
	if err != nil {
		return nil
	}
	// Any change after a write consumes its marker, even text that read
	// skips, so a later copy of the same text still syncs.
	own := item != nil && string(item.Data) == b.written
	b.written = ""
	if own {
		return nil
	}
	return item
}

// GetClipboardSequenceNumber changes on every copy, like macOS changeCount.
func (b *windowsBackend) Watch(ctx context.Context) (<-chan ChangeEvent, error) {
	ch := make(chan ChangeEvent, 1)
	go func() {
		defer close(ch)
		ticker := time.NewTicker(b.opts.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			item := b.next(ctx)
			if item == nil {
				continue
			}
			select {
			case ch <- ChangeEvent{Item: item}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}
