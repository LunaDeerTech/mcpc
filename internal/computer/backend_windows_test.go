//go:build windows

package computer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"unsafe"
)

func TestWindowsNativeInputLayout(t *testing.T) {
	// An incorrect union size makes SendInput silently reject all input.
	var input winInput
	wantSize, wantOffset := uintptr(40), uintptr(8)
	if unsafe.Sizeof(uintptr(0)) == 4 {
		wantSize, wantOffset = 28, 4
	}
	if unsafe.Sizeof(input) != wantSize || unsafe.Offsetof(input.Data) != wantOffset {
		t.Fatalf("INPUT ABI: size=%d union offset=%d; want %d, %d", unsafe.Sizeof(input), unsafe.Offsetof(input.Data), wantSize, wantOffset)
	}
	if unsafe.Offsetof(winBitmapInfo{}.Colors) != 40 {
		t.Fatal("BITMAPINFOHEADER must be exactly 40 bytes")
	}
	key := winKeyboardInput{Scan: 0xD83D, Flags: winKeyUnicode | winKeyUp, ExtraInfo: 42}
	event := winKeyboardEvent(key)
	if event.Type != 1 || *(*winKeyboardInput)(unsafe.Pointer(&event.Data)) != key {
		t.Fatal("keyboard union did not preserve Unicode flags and UTF-16 scan unit")
	}
}

func TestWindowsChordCancellationReleasesPressedKeys(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	keys := []winKeyboardInput{{VK: 0x11}, {VK: 0x10}, {VK: 'A'}}
	var sent []winKeyboardInput
	err := winPressKeys(ctx, keys, func(input winInput) error {
		sent = append(sent, *(*winKeyboardInput)(unsafe.Pointer(&input.Data)))
		if len(sent) == 2 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if len(sent) != 4 {
		t.Fatalf("expected two key-downs and two releases, got %v", sent)
	}
	for i, expected := range []uint16{0x11, 0x10, 0x10, 0x11} {
		if sent[i].VK != expected || (sent[i].Flags&winKeyUp != 0) != (i >= 2) {
			t.Fatalf("key %d has incorrect release order: %+v", i, sent[i])
		}
	}
}

func TestWindowsChordFailureStillReleasesAllKeys(t *testing.T) {
	downFailure, upFailure := errors.New("down failed"), errors.New("up failed")
	keys := []winKeyboardInput{{VK: 0x11}, {VK: 0x10}, {VK: 'A'}}
	var sent []winKeyboardInput
	err := winPressKeys(context.Background(), keys, func(input winInput) error {
		key := *(*winKeyboardInput)(unsafe.Pointer(&input.Data))
		sent = append(sent, key)
		if key.VK == 'A' {
			return downFailure
		}
		if key.VK == 0x10 && key.Flags&winKeyUp != 0 {
			return upFailure
		}
		return nil
	})
	if !errors.Is(err, downFailure) || !errors.Is(err, upFailure) {
		t.Fatalf("expected both injection and cleanup failures, got %v", err)
	}
	if len(sent) != 5 || sent[4].VK != 0x11 || sent[4].Flags&winKeyUp == 0 {
		t.Fatalf("failed release prevented remaining cleanup: %+v", sent)
	}
}

func TestWindowsChordAlreadyCanceledDoesNotInject(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := winPressKeys(ctx, []winKeyboardInput{{VK: 'A'}}, func(winInput) error {
		t.Fatal("injected input after cancellation")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestWindowsUnicodeUsesUTF16SurrogatePairs(t *testing.T) {
	for _, test := range []struct {
		character rune
		units     []uint16
	}{
		{'中', []uint16{0x4E2D}},
		{'😀', []uint16{0xD83D, 0xDE00}},
	} {
		keys := winRuneKeys(test.character, 0)
		if len(keys) != len(test.units) {
			t.Fatalf("%q: got %d units, expected %d", test.character, len(keys), len(test.units))
		}
		for i, key := range keys {
			if key.VK != 0 || key.Scan != test.units[i] || key.Flags != winKeyUnicode {
				t.Fatalf("%q: UTF-16 unit %d = %+v", test.character, i, key)
			}
		}
	}
}

func TestWindowsTypingBatchesWholeCharacters(t *testing.T) {
	text := strings.Repeat("a", 31) + "😀中"
	var batches []int
	var downs []uint16
	err := winTypeText(context.Background(), text, 0, func(events []winInput) (int, error) {
		batches = append(batches, len(events))
		for i := 0; i < len(events); i += 2 {
			down := *(*winKeyboardInput)(unsafe.Pointer(&events[i].Data))
			up := *(*winKeyboardInput)(unsafe.Pointer(&events[i+1].Data))
			if down.Flags != winKeyUnicode || up.Flags != winKeyUnicode|winKeyUp || up.Scan != down.Scan {
				t.Fatalf("expected one Unicode key down/up pair, got %+v followed by %+v", down, up)
			}
			downs = append(downs, down.Scan)
		}
		return len(events), nil
	})
	if err != nil || !slices.Equal(batches, []int{62, 6}) || !slices.Equal(downs[31:], []uint16{0xD83D, 0xDE00, 0x4E2D}) {
		t.Fatalf("unexpected batches %v, UTF-16 units %v, error %v", batches, downs, err)
	}
}

func TestWindowsTypingPartialSendReleasesWithoutRetyping(t *testing.T) {
	for _, accepted := range []int{0, 2, 3} {
		blocked := errors.New("injection blocked")
		calls := 0
		err := winTypeText(context.Background(), "a中bc", 0, func(events []winInput) (int, error) {
			calls++
			if calls == 1 {
				return accepted, blocked
			}
			key := *(*winKeyboardInput)(unsafe.Pointer(&events[0].Data))
			if len(events) != 1 || key.Scan != '中' || key.Flags != winKeyUnicode|winKeyUp {
				t.Fatalf("accepted %d: expected only a release for 中, got %+v", accepted, events)
			}
			return 1, nil
		})
		if !errors.Is(err, blocked) || calls != 1+accepted%2 {
			t.Fatalf("accepted %d: got %d calls and error %v", accepted, calls, err)
		}
	}
}

func TestWindowsTypingCanceledBetweenBatches(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	err := winTypeText(ctx, strings.Repeat("😀", 40), 0, func(events []winInput) (int, error) {
		calls++
		cancel()
		return len(events), nil
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("canceled text used %d calls, got %v", calls, err)
	}
}
