package iphone

import (
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/narasaka/universal-clipboard/internal/phone"
)

func TestParseHandoff(t *testing.T) {
	for data, want := range map[string]handoff{
		"0c0e08e20071df76906ea1fec44931c110067e1d91b55a38": {true, 226},
		"10067e1d91b55a380c0e001c0171df76906ea1fec44931c1": {false, 284},
		"10067e1d91b55a38":                   {},
		"0c0e08e200":                         {},
		"0100000000000000000000000080000000": {},
	} {
		raw, err := hex.DecodeString(data)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := parseHandoff(raw); got != want || ok != (want != handoff{}) {
			t.Errorf("%s: got %+v, %v", data, got, ok)
		}
	}
}

func handoffData(clipboard bool, counter byte) []byte {
	status := byte(0)
	if clipboard {
		status = clipboardAvailable
	}
	return []byte{handoffType, 3, status, counter, 0}
}

func TestSignalFilter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var rung atomic.Int32
		var foundCopy atomic.Bool
		var f *signalFilter
		f = newSignalFilter(func() { rung.Add(1); f.result(foundCopy.Load()) })
		expect := func(want int32, what string) {
			t.Helper()
			synctest.Wait()
			if got := rung.Swap(0); got != want {
				t.Fatalf("%s: %d visits, want %d", what, got, want)
			}
		}
		f.hear("phone", handoffData(false, 1))
		expect(0, "app switch without a copy")
		f.hear("phone", handoffData(true, 2))
		f.hear("phone", handoffData(true, 2))
		expect(1, "repeated signal")

		for counter := range byte(100) {
			f.hear("neighbor", handoffData(true, counter))
			time.Sleep(10 * time.Second)
		}
		time.Sleep(maxUnhelpfulDelay)
		synctest.Wait()
		if got := rung.Swap(0); got < 2 || got > 16 {
			t.Fatalf("neighbor caused %d visits in 1000 seconds", got)
		}

		f.hear("phone", handoffData(true, 3))
		expect(0, "signal after an unhelpful one")
		foundCopy.Store(true)
		time.Sleep(unhelpfulDelay)
		expect(1, "delayed signal")
		for counter := range byte(5) {
			f.hear("phone", handoffData(true, 10+counter))
			expect(1, "trusted phone")
		}
	})
}

func TestVisitSyncsOnlyNewCopies(t *testing.T) {
	pushed := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		pushed <- string(data)
	}))
	defer server.Close()
	board := snapshot{revision{"board", 1}, []any{dict{"types": []any{textTypes[0]}, "data": dict{textTypes[0]: dict{"data": []byte("old")}}}}}
	request := func(req dict) (snapshot, error) {
		if req["command"] == "SET" {
			board = snapshot{revision{"board", board.count + 1}, req["items"].([]any)}
		}
		return board, nil
	}
	v := &visitor{limit: 100, client: phone.Client{URL: server.URL, Origin: origin}, filter: newSignalFilter(func() {})}
	visit := func(job phone.Job) {
		t.Helper()
		if err := v.sync(context.Background(), request, job); err != nil {
			t.Fatal(err)
		}
	}
	visit(phone.Job{})
	visit(phone.Job{Fetch: true})
	visit(phone.Job{Text: "from the computer"})
	visit(phone.Job{Fetch: true})
	if len(pushed) != 0 {
		t.Fatalf("pushed %q without a new phone copy", <-pushed)
	}
	board = snapshot{revision{"board", 9}, []any{dict{"types": []any{textTypes[0]}, "data": dict{textTypes[0]: dict{"data": []byte("new")}}}}}
	visit(phone.Job{Fetch: true})
	visit(phone.Job{Fetch: true})
	if len(pushed) != 1 || <-pushed != "new" {
		t.Fatal("expected the new phone copy once")
	}

	text := func() string {
		return string(board.items[0].(dict)["data"].(dict)[textTypes[0]].(dict)["data"].([]byte))
	}
	visit(phone.Job{Text: "waited for a sleeping phone", Late: true})
	if got := text(); got != "waited for a sleeping phone" {
		t.Fatalf("a waiting copy did not reach an unchanged pasteboard: %q", got)
	}
	board = snapshot{revision{"board", 20}, []any{dict{"types": []any{textTypes[0]}, "data": dict{textTypes[0]: dict{"data": []byte("copied while away")}}}}}
	visit(phone.Job{Text: "older copy from the computer", Late: true})
	if got := text(); got != "copied while away" {
		t.Fatalf("a waiting copy replaced a newer iPhone copy: %q", got)
	}
	select {
	case got := <-pushed:
		if got != "copied while away" {
			t.Fatalf("sent %q to the computer", got)
		}
	default:
		t.Fatal("the newer iPhone copy never reached the computer")
	}
	visit(phone.Job{Text: "next copy from the computer", Late: true})
	if got := text(); got != "next copy from the computer" {
		t.Fatalf("a later waiting copy was dropped: %q", got)
	}
}
