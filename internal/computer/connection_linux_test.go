//go:build linux

package computer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jezek/xgb/xproto"
)

func TestX11DisplayParsing(t *testing.T) {
	for _, tc := range []struct {
		display, network, address string
		screen                    int
	}{
		{":2", "unix", "/tmp/.X11-unix/X2", 0},
		{"unix/:3.1", "unix", "/tmp/.X11-unix/X3", 1},
		{"localhost:10.2", "tcp", "localhost:6010", 2},
		{"tcp/[::1]:4", "tcp", "[::1]:6004", 0},
		{"/tmp/example/socket:5", "unix", "/tmp/example/socket:5", 0},
	} {
		addr, err := parseX11Display(tc.display)
		if err != nil || addr.network != tc.network || addr.address != tc.address || addr.screen != tc.screen {
			t.Errorf("parse %q = %+v, %v", tc.display, addr, err)
		}
	}
	for _, display := range []string{"", "hello", ":-1", ":1.-1", ":60000", "udp/host:2"} {
		if _, err := parseX11Display(display); err == nil {
			t.Errorf("accepted invalid DISPLAY %q", display)
		}
	}
}

func TestX11AuthorityMatchesDisplay(t *testing.T) {
	var file bytes.Buffer
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for _, display := range []string{"42", "43"} {
		_ = binary.Write(&file, binary.BigEndian, uint16(256))
		for _, field := range []string{hostname, display, "MIT-MAGIC-COOKIE-1", display + "0123456789abcd"} {
			_ = binary.Write(&file, binary.BigEndian, uint16(len(field)))
			file.WriteString(field)
		}
	}
	filename := filepath.Join(t.TempDir(), "Xauthority")
	if err := os.WriteFile(filename, file.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XAUTHORITY", filename)
	cookie, err := x11Authority(x11Address{display: "43"})
	if err != nil || cookie != hex.EncodeToString([]byte("430123456789abcd")) {
		t.Fatalf("authority lookup = %q, %v", cookie, err)
	}
	if cookie, err := x11Authority(x11Address{display: "44"}); err != nil || cookie != "" {
		t.Fatalf("wrong display matched = %q, %v", cookie, err)
	}
	t.Setenv("XAUTHORITY", t.TempDir())
	if _, err := x11Authority(x11Address{}); err == nil {
		t.Fatal("accepted non-regular XAUTHORITY")
	}
}

func TestX11CancellationBoundsUnresponsiveServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	if port < 6000 {
		t.Skip("ephemeral port cannot represent X11 display")
	}
	t.Setenv("XAUTHORITY", filepath.Join(t.TempDir(), "missing"))
	requestArrived := make(chan struct{})
	serverDone := make(chan struct{})
	defer close(serverDone)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Accept the setup and deliberately stop responding to protocol requests.
		header := make([]byte, 12)
		if _, err := io.ReadFull(conn, header); err != nil {
			return
		}
		pad := func(n uint16) int { return (int(n) + 3) &^ 3 }
		n := pad(binary.LittleEndian.Uint16(header[6:8])) + pad(binary.LittleEndian.Uint16(header[8:10]))
		if _, err := io.CopyN(io.Discard, conn, int64(n)); err != nil {
			return
		}
		setup := xproto.SetupInfo{Status: 1, ProtocolMajorVersion: 11, Length: 8, ResourceIdBase: 1 << 20, ResourceIdMask: (1 << 20) - 1, MaximumRequestLength: 65535}
		if _, err := conn.Write(setup.Bytes()); err != nil {
			return
		}
		if _, err := io.ReadFull(conn, make([]byte, 4)); err != nil {
			return
		}
		close(requestArrived)
		<-serverDone
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, closeConn, err := connectX11(ctx, fmt.Sprintf("127.0.0.1:%d", port-6000))
	if err != nil {
		t.Fatal(err)
	}
	defer closeConn()
	done := make(chan error, 1)
	go func() { _, err := xproto.GetInputFocus(conn).Reply(); done <- err }()
	select {
	case <-requestArrived:
	case <-time.After(time.Second):
		t.Fatal("request never reached fake X server")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("unresponsive server returned success")
		}
	case <-time.After(x11CleanupTimeout + time.Second):
		t.Fatal("X11 request did not return after cancellation cleanup deadline")
	}
}
