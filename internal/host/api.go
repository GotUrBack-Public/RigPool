package host

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/chat"
	"github.com/GotUrBack-Public/RigPool/internal/link"
	"github.com/GotUrBack-Public/RigPool/internal/web"
)

// handler is the public API: OpenAI-compatible under /v1/, plus RigPool's own
// status, chats and page. llama-server's other endpoints stay private.
func (h *Host) handler() http.Handler {
	runner := h.Runner
	if runner == nil {
		runner = chat.Llama{Backend: h, Key: h.backendKey}
	}
	h.chats = chat.New(runner, h)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		s := h.State()
		code := http.StatusOK
		if s.Phase != Ready {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, map[string]string{"status": string(s.Phase), "message": s.Message})
	})
	mux.HandleFunc("GET /rigpool/status", h.guard(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, h.State())
	}))
	mux.HandleFunc("/v1/", h.guard(h.proxy))
	h.chatRoutes(mux)
	// Without data, so the page is there before anybody has entered a key.
	mux.Handle("/", web.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "Diese Adresse gibt es nicht. Die API liegt unter /v1/.")
	})))
	return mux
}

// guard checks the API key. Without a key only this PC can connect, but web
// pages open in its browser could too, so requests from foreign sites are refused.
func (h *Host) guard(next http.HandlerFunc) http.HandlerFunc {
	want := sha256.Sum256([]byte(h.APIKey))
	return func(w http.ResponseWriter, r *http.Request) {
		if h.APIKey != "" {
			key, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			got := sha256.Sum256([]byte(key))
			if r.Method != http.MethodOptions && subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
				writeError(w, http.StatusUnauthorized, "invalid_api_key", "API-Schlüssel fehlt oder ist falsch.")
				return
			}
		} else if !isLocalName(r.Host) || !isLocalOrigin(r.Header.Get("Origin")) {
			writeError(w, http.StatusForbidden, "forbidden", "Zugriff von fremden Webseiten ist gesperrt. Mit --api-key wird er möglich.")
			return
		}
		next(w, r)
	}
}

func isLocalOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && isLocalName(u.Host)
}

func isLocalName(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return strings.EqualFold(host, "localhost") || err == nil && ip.Unmap().IsLoopback()
}

func (h *Host) proxy(w http.ResponseWriter, r *http.Request) {
	state, backend, _ := h.snapshot()
	if backend == nil {
		h.unavailable(w, state)
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(backend)
			p.Out.Header.Set("Authorization", "Bearer "+h.backendKey)
			// The body is closed as soon as the answer begins. llama-server can
			// be that quick while the transport still checks whether the body
			// really ends here, and that would break the connection.
			if n := p.In.ContentLength; n > 0 {
				p.Out.Body = struct {
					io.Reader
					io.Closer
				}{io.LimitReader(p.In.Body, n), p.In.Body}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
				resp.Body = &streamBody{ReadCloser: resp.Body, reason: func() string {
					return h.reasonAfterCut(r.Context(), backend).Message
				}}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				h.unavailable(w, h.reasonAfterCut(r.Context(), backend))
			}
		},
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	rp.ServeHTTP(w, r)
}

// reasonAfterCut waits for the supervisor to find out why llama-server
// stopped answering. That takes a moment longer than the broken connection.
func (h *Host) reasonAfterCut(ctx context.Context, backend *url.URL) State {
	timeout := time.After(h.BeatTimeout + time.Second)
	for {
		state, current, changed := h.snapshot()
		if current != backend {
			return state
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return state
		case <-timeout:
			return State{Phase: Failed, Message: "Das Programm llama-server hat die Anfrage abgebrochen"}
		}
	}
}

func (h *Host) unavailable(w http.ResponseWriter, s State) {
	w.Header().Set("Retry-After", "5")
	writeError(w, http.StatusServiceUnavailable, "pool_"+string(s.Phase), s.Message)
}

// streamBody turns a reply that breaks off mid-stream into a readable error.
// Without it a client could mistake half an answer for a complete one.
type streamBody struct {
	io.ReadCloser
	reason func() string
	tail   io.Reader
}

func (b *streamBody) Read(p []byte) (int, error) {
	if b.tail != nil {
		return b.tail.Read(p)
	}
	n, err := b.ReadCloser.Read(p)
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return n, err
	}
	event, _ := json.Marshal(errorBody(http.StatusServiceUnavailable, "pool_failed", b.reason()))
	b.tail = strings.NewReader("\n\ndata: " + string(event) + "\n\n")
	return n, nil
}

// errorBody follows the OpenAI error format, so that clients display it.
func errorBody(code int, kind, msg string) map[string]any {
	return map[string]any{"error": map[string]any{"message": msg, "type": kind, "code": code}}
}

func writeError(w http.ResponseWriter, code int, kind, msg string) {
	writeJSON(w, code, errorBody(code, kind, msg))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// CheckAPIAddr refuses to open the API to the network without a key.
func CheckAPIAddr(addr, key string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return errors.New("API-Adresse " + addr + " ist ungültig, erwartet wird IP:Port")
	}
	if key == "" && !isLocalName(host) {
		return errors.New("die API soll im Netz erreichbar sein, dafür ist --api-key Pflicht")
	}
	if ip, err := netip.ParseAddr(host); err == nil && !ip.IsUnspecified() && !link.IsLAN(ip) {
		return errors.New("die API darf nur auf einer Adresse im lokalen Netz lauschen")
	}
	return nil
}
