//go:build linux

package computer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

const x11CleanupTimeout = 2 * time.Second

// xgb's generated extension Init functions mutate process-global event/error
// maps while each active connection reads them without locks. Luna needs only
// RandR replies and XTEST requests, so register opcodes per connection instead.
// Register generic extension errors before any connections start, ensuring a
// hotplug-related BadOutput/BadCrtc still completes its waiting request.
func init() {
	for code := 128; code <= 255; code++ {
		xgb.NewErrorFuncs[code] = func(buf []byte) xgb.Error {
			return x11ExtensionError{code: buf[1], sequence: xgb.Get16(buf[2:]), resource: xgb.Get32(buf[4:])}
		}
	}
}

type x11ExtensionError struct {
	code     byte
	sequence uint16
	resource uint32
}

func (e x11ExtensionError) SequenceId() uint16 { return e.sequence }
func (e x11ExtensionError) BadId() uint32      { return e.resource }
func (e x11ExtensionError) Error() string      { return fmt.Sprintf("X11 extension error %d", e.code) }

func initX11Extension(conn *xgb.Conn, name string) error {
	reply, err := xproto.QueryExtension(conn, uint16(len(name)), name).Reply()
	if err != nil {
		return err
	}
	if reply == nil || !reply.Present {
		return fmt.Errorf("X11 extension %s is unavailable", name)
	}
	conn.ExtLock.Lock()
	conn.Extensions[name] = reply.MajorOpcode
	conn.ExtLock.Unlock()
	return nil
}

type x11Address struct {
	network, address, host, display string
	screen                          int
}

func parseX11Display(display string) (x11Address, error) {
	var addr x11Address
	colon := strings.LastIndex(display, ":")
	if colon < 0 {
		return addr, errors.New("invalid DISPLAY: expected host:display.screen")
	}
	host, number := display[:colon], display[colon+1:]
	if dot := strings.IndexByte(number, '.'); dot >= 0 {
		screen, err := strconv.Atoi(number[dot+1:])
		if err != nil || screen < 0 || screen > 255 {
			return addr, errors.New("invalid X11 screen number")
		}
		addr.screen = screen
		number = number[:dot]
	}
	n, err := strconv.Atoi(number)
	if err != nil || n < 0 || n > 59535 {
		return addr, errors.New("invalid X11 display number")
	}
	addr.display = strconv.Itoa(n)
	if strings.HasPrefix(host, "/") {
		addr.network, addr.address = "unix", host+":"+addr.display
		return addr, nil
	}
	protocol := "tcp"
	if slash := strings.LastIndexByte(host, '/'); slash >= 0 {
		protocol, host = host[:slash], host[slash+1:]
	}
	if host == "" || host == "unix" || protocol == "unix" {
		addr.network, addr.address = "unix", "/tmp/.X11-unix/X"+addr.display
		return addr, nil
	}
	if protocol != "tcp" && protocol != "tcp4" && protocol != "tcp6" {
		return addr, errors.New("unsupported DISPLAY transport")
	}
	addr.host = strings.Trim(host, "[]")
	addr.network, addr.address = protocol, net.JoinHostPort(addr.host, strconv.Itoa(6000+n))
	return addr, nil
}

// xgb.NewConn uses net.Dial without a deadline. Dial explicitly and keep a
// deadline on the underlying socket, including X11's initial authentication.
// Cancellation leaves a short grace period to release keys and restore maps;
// an unresponsive X server can never hold Luna's desktop queue indefinitely.
func connectX11(ctx context.Context, display string) (*xgb.Conn, func(), error) {
	addr, err := parseX11Display(display)
	if err != nil {
		return nil, nil, err
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	raw, err := dialer.DialContext(ctx, addr.network, addr.address)
	if err != nil {
		return nil, nil, err
	}
	var mu sync.Mutex
	deadline := time.Now().Add(3 * time.Second)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	_ = raw.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		_ = raw.SetDeadline(time.Now().Add(x11CleanupTimeout))
	})
	closeRaw := func() { stop(); _ = raw.Close() }
	cookie, err := x11Authority(addr)
	if err != nil {
		closeRaw()
		return nil, nil, err
	}
	var conn *xgb.Conn
	if cookie != "" {
		conn, err = xgb.NewConnNetWithCookieHex(raw, cookie)
	} else {
		conn, err = xgb.NewConnNet(raw)
	}
	if err != nil {
		closeRaw()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, nil, err
	}
	// Key mapping changes produce MappingNotify events on every connection.
	// Drain them even though this client does not need to interpret them, so
	// xgb's event queue cannot block replies or cancellation on large inputs.
	go func() {
		for {
			event, eventErr := conn.WaitForEvent()
			if event == nil && eventErr == nil {
				return
			}
		}
	}()
	// NewConnNet has no DISPLAY metadata; these fields are needed by Setup.
	conn.DisplayNumber, _ = strconv.Atoi(addr.display)
	conn.DefaultScreen = addr.screen
	mu.Lock()
	deadline = time.Now().Add(30 * time.Second)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if ctx.Err() != nil {
		deadline = time.Now()
	}
	_ = raw.SetDeadline(deadline.Add(x11CleanupTimeout))
	mu.Unlock()
	return conn, func() {
		stop()
		_ = raw.SetDeadline(time.Now().Add(x11CleanupTimeout))
		conn.Close() // xgb closes raw after flushing its pending protocol work.
	}, nil
}

// Read only regular, bounded authority files. Cookies stay in memory and never
// appear in errors. Unlike NewConnNet, this lookup respects DISPLAY's number.
func x11Authority(addr x11Address) (string, error) {
	filename := os.Getenv("XAUTHORITY")
	if filename == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", nil
		}
		filename = filepath.Join(home, ".Xauthority")
	}
	info, err := os.Stat(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read XAUTHORITY: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return "", errors.New("XAUTHORITY must be a regular file smaller than 1 MiB")
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		return "", fmt.Errorf("read XAUTHORITY: %w", err)
	}
	r := bytes.NewReader(data)
	readField := func() ([]byte, error) {
		var n uint16
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return nil, err
		}
		field := make([]byte, n)
		_, err := io.ReadFull(r, field)
		return field, err
	}
	hostname, _ := os.Hostname()
	for r.Len() > 0 {
		var family uint16
		if err := binary.Read(r, binary.BigEndian, &family); err != nil {
			return "", errors.New("invalid XAUTHORITY record")
		}
		fields := make([][]byte, 4)
		for i := range fields {
			fields[i], err = readField()
			if err != nil {
				return "", errors.New("invalid XAUTHORITY record")
			}
		}
		address, number, name, cookie := fields[0], string(fields[1]), string(fields[2]), fields[3]
		matches := family == 65535 || (family == 256 && (string(address) == hostname || string(address) == addr.host))
		if family == 0 || family == 6 {
			ip := net.ParseIP(addr.host)
			matches = ip != nil && ip.Equal(net.IP(address))
		}
		if matches && (number == "" || number == addr.display) && name == "MIT-MAGIC-COOKIE-1" && len(cookie) == 16 {
			return hex.EncodeToString(cookie), nil
		}
	}
	return "", nil
}
