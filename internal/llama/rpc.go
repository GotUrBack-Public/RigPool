package llama

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/proc"
)

const rpcStartTimeout = 60 * time.Second // GPU drivers can take a while

// RPCOptions are passed to ggml-rpc-server.
type RPCOptions struct {
	Devices string // for -d, empty for its default
	Threads int    // 0 for the default
	Cache   bool   // keep received weights on disk
}

// RPCServer is a running ggml-rpc-server. It listens on loopback only.
type RPCServer struct {
	Addr    string
	Devices []Device
	*proc.Process
}

// Problem says why the server ended.
func (s *RPCServer) Problem() string {
	text := proc.ExitText(s.Err())
	if l := FirstError(s.LastLines()); l != "" {
		text += ": " + l
	}
	return text
}

// StartRPC starts ggml-rpc-server and waits until it accepts connections.
func (in Install) StartRPC(ctx context.Context, o RPCOptions) (*RPCServer, error) {
	port, err := FreePort()
	if err != nil {
		return nil, err
	}
	args := []string{"-H", "127.0.0.1", "-p", strconv.Itoa(port)}
	if o.Devices != "" {
		args = append(args, "-d", o.Devices)
	}
	if o.Threads > 0 {
		args = append(args, "-t", strconv.Itoa(o.Threads))
	}
	if o.Cache {
		args = append(args, "-c")
	}
	var mu sync.Mutex
	var devices []Device
	listed := make(chan struct{})
	p, err := proc.Start(in.RPCPath, args, Env(), func(line string) {
		slog.Debug("ggml-rpc-server", "ausgabe", line)
		if d, ok := ParseDevice(line); ok {
			mu.Lock()
			devices = append(devices, d)
			mu.Unlock()
		} else if strings.HasPrefix(strings.TrimSpace(line), "transport ") {
			select { // this line follows the device list
			case <-listed:
			default:
				close(listed)
			}
		}
	})
	if err != nil {
		return nil, fmt.Errorf("ggml-rpc-server startet nicht: %w", err)
	}
	s := &RPCServer{Addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), Process: p}
	if err := s.waitListening(ctx); err != nil {
		p.Stop()
		return nil, err
	}
	select { // the port can be open before its output has reached us
	case <-listed:
	case <-time.After(2 * time.Second):
	}
	mu.Lock()
	s.Devices = slices.Clone(devices)
	mu.Unlock()
	if len(s.Devices) == 0 {
		p.Stop()
		return nil, errors.New("ggml-rpc-server nennt kein nutzbares Gerät")
	}
	return s, nil
}

// waitListening probes the port. That is only safe before the first real
// connection, because ggml-rpc-server serves a single client at a time.
func (s *RPCServer) waitListening(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, rpcStartTimeout)
	defer cancel()
	d := net.Dialer{Timeout: 500 * time.Millisecond}
	for {
		if c, err := d.DialContext(ctx, "tcp4", s.Addr); err == nil {
			c.Close()
			return nil
		}
		select {
		case <-s.Done():
			return fmt.Errorf("ggml-rpc-server ist beim Start ausgefallen: %s: %s", proc.ExitText(s.Err()), ErrorOrLastLine(s.LastLines()))
		case <-ctx.Done():
			return fmt.Errorf("ggml-rpc-server ist nach %s nicht bereit", rpcStartTimeout)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// FreePort finds an unused loopback port.
func FreePort() (int, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}
