// Package results is the private worker-to-service match-result ingestion
// endpoint (the Python service's results_api.py); never a client password
// endpoint. Authenticated gameplay workers POST one round's document to
// /v1/results with a per-worker bearer secret; documents are recorded on the
// shared ladder idempotently.
//
// The listener must be loopback: remote workers reach it through an
// authenticated tunnel. Responses are HTTP/1.0 with a small JSON body and
// the connection is closed after each request:
//
//	201 {"inserted":true,"credited":...}   newly recorded
//	200 {"inserted":false,"credited":...}  identical retry
//	400 {"error":"invalid-result"}         malformed request or document
//	401 {"error":"worker-authentication-required"}
//	403 {"error":"worker-scope"}           another worker's name or product
//	409 {"error":"conflicting-result"}     same identity, different content
//	422 {"error":"unknown-account"}
//	503 {"error":"capacity"} or {"error":"result-store-unavailable"}
package results

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
)

const (
	MaxBody        = 65536
	maxHeader      = 8192
	maxKeyring     = 16384
	maxKeyFile     = 256
	maxGrants      = 32
	maxActive      = 32
	requestTimeout = 10 * time.Second
	// recordTimeout bounds a store write, as the Python store's SQLite lock wait.
	recordTimeout = 10 * time.Second
	lingerTimeout = 500 * time.Millisecond
	minSecret     = 32
	maxSecret     = 256
)

// Grant is one worker's private credential and product scope. Its secret is
// never formatted or logged.
type Grant struct {
	worker   string
	secret   []byte
	products []string
}

// NewGrant validates a grant: the worker is a result token, the secret 32 to
// 256 printable non-space ASCII bytes, and the product scope a non-empty
// list of tokens.
func NewGrant(worker string, secret []byte, products ...string) (Grant, error) {
	if err := ladder.Token(worker); err != nil {
		return Grant{}, errors.New("invalid worker name")
	}
	if len(secret) < minSecret || len(secret) > maxSecret || slices.ContainsFunc(secret, func(c byte) bool { return c < 33 || c > 126 }) {
		return Grant{}, errors.New("private printable worker key of at least 32 bytes required")
	}
	if len(products) == 0 {
		return Grant{}, errors.New("explicit worker product scope required")
	}
	for _, p := range products {
		if err := ladder.Token(p); err != nil {
			return Grant{}, errors.New("invalid worker product")
		}
	}
	return Grant{worker: worker, secret: slices.Clone(secret), products: slices.Clone(products)}, nil
}

func (g Grant) Worker() string     { return g.worker }
func (g Grant) Products() []string { return slices.Clone(g.products) }

func (g Grant) String() string {
	return fmt.Sprintf("Grant(worker=%s, products=%v)", g.worker, g.products)
}
func (g Grant) LogValue() slog.Value       { return slog.StringValue(g.String()) }
func (g Grant) Format(f fmt.State, _ rune) { io.WriteString(f, g.String()) }

func uniqueGrants(grants []Grant) bool {
	for i, a := range grants {
		for _, b := range grants[:i] {
			if a.worker == b.worker || bytes.Equal(a.secret, b.secret) {
				return false
			}
		}
	}
	return true
}

// LoadGrants reads the worker keyring: a JSON list of 1 to 32 objects with
// exactly "worker", "key_file" and "products". A relative key_file is
// relative to the keyring's directory; the key is the file's content without
// surrounding ASCII whitespace. Worker names and secrets must be unique.
func LoadGrants(path string) ([]Grant, error) {
	raw, err := readLimited(path, maxKeyring, "worker keyring")
	if err != nil {
		return nil, err
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) < 1 || len(rows) > maxGrants {
		return nil, errors.New("bounded worker keyring required")
	}
	resolved, err := filepath.Abs(path)
	if err == nil {
		resolved, err = filepath.EvalSymlinks(resolved)
	}
	if err != nil {
		return nil, err
	}
	base := filepath.Dir(resolved)
	grants := make([]Grant, 0, len(rows))
	for _, row := range rows {
		var worker, keyFile string
		var products []string
		_, hasWorker := row["worker"]
		_, hasKey := row["key_file"]
		_, hasProducts := row["products"]
		if len(row) != 3 || !hasWorker || !hasKey || !hasProducts ||
			json.Unmarshal(row["worker"], &worker) != nil || json.Unmarshal(row["key_file"], &keyFile) != nil ||
			json.Unmarshal(row["products"], &products) != nil || products == nil || keyFile == "" {
			return nil, errors.New("invalid worker keyring row")
		}
		if !filepath.IsAbs(keyFile) {
			keyFile = filepath.Join(base, keyFile)
		}
		secret, err := readLimited(keyFile, maxKeyFile, "worker key")
		if err != nil {
			return nil, err
		}
		g, err := NewGrant(worker, bytes.Trim(secret, " \t\n\r\v\f"), products...)
		if err != nil {
			return nil, err
		}
		grants = append(grants, g)
	}
	if !uniqueGrants(grants) {
		return nil, errors.New("unique worker names and credentials required")
	}
	return grants, nil
}

// readLimited reads a regular file (symlinks followed) of at most limit bytes;
// O_NONBLOCK keeps a FIFO from blocking the open before the regular-file check.
func readLimited(path string, limit int64, what string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", what)
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%s too large", what)
	}
	return raw, nil
}

// Recorder stores normalized results (*ladder.Ladder).
type Recorder interface {
	Record(ctx context.Context, report ladder.Report) (ladder.Receipt, error)
}

// Handler serves the results endpoint.
type Handler struct {
	store  Recorder
	grants []Grant
	log    *slog.Logger
	active atomic.Int32
	// recordTimeout outside tests.
	recordWait time.Duration
}

// NewHandler checks the grants (1 to 32, unique names and secrets).
func NewHandler(store Recorder, grants []Grant, log *slog.Logger) (*Handler, error) {
	if store == nil || len(grants) == 0 {
		return nil, errors.New("concrete result store and private worker grants required")
	}
	if len(grants) > maxGrants || slices.ContainsFunc(grants, func(g Grant) bool { return g.worker == "" }) {
		return nil, errors.New("bounded typed worker grants required")
	}
	if !uniqueGrants(grants) {
		return nil, errors.New("unique worker grants required")
	}
	if log == nil {
		log = slog.Default()
	}
	return &Handler{store: store, grants: slices.Clone(grants), log: log, recordWait: recordTimeout}, nil
}

// Listen opens the loopback results listener (127.0.0.1:port).
func Listen(port int) (net.Listener, error) {
	return net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
}

// Serve accepts on a loopback listener (refusing any other) until ctx ends,
// then closes it and its connections and waits for their handlers.
func (h *Handler) Serve(ctx context.Context, listener net.Listener) error {
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() {
		listener.Close()
		return errors.New("worker results listener must be loopback; use an authenticated tunnel")
	}
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	var backoff time.Duration
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if temporary(err) {
				backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(backoff):
				}
				continue
			}
			return err
		}
		backoff = 0
		wg.Go(func() { h.ServeConn(ctx, conn) })
	}
}

// temporary matches accept errors that a later Accept may not repeat, such
// as running out of file descriptors (EMFILE).
func temporary(err error) bool {
	var t interface {
		Temporary() bool
		Timeout() bool
	}
	return errors.As(err, &t) && (t.Temporary() || t.Timeout())
}

type outcome struct {
	status string
	body   any
}

var (
	invalidResult = outcome{"400 Bad Request", map[string]string{"error": "invalid-result"}}
	errSilent     = errors.New("connection lost")
)

type receiptBody struct {
	Inserted bool `json:"inserted"`
	Credited bool `json:"credited"`
}

// ServeConn handles one connection: one request, one response, close. Ending
// ctx closes the connection.
func (h *Handler) ServeConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	result := outcome{"503 Service Unavailable", map[string]string{"error": "capacity"}}
	if h.active.Add(1) <= maxActive {
		var err error
		result, err = h.handle(ctx, conn)
		if errors.Is(err, errSilent) {
			h.active.Add(-1)
			return
		}
	}
	h.active.Add(-1) // the response and graceful close do not hold a slot
	body, _ := json.Marshal(result.body)
	response := "HTTP/1.0 " + result.status + "\r\nContent-Type: application/json\r\nContent-Length: " +
		strconv.Itoa(len(body)) + "\r\nConnection: close\r\n\r\n" + string(body)
	conn.SetWriteDeadline(time.Now().Add(requestTimeout))
	if _, err := io.WriteString(conn, response); err != nil {
		return
	}
	// Close gracefully: a close with unread request bytes would reset the
	// connection and could discard the response before the worker reads it.
	if tcp, ok := conn.(*net.TCPConn); ok {
		tcp.CloseWrite()
		tcp.SetReadDeadline(time.Now().Add(lingerTimeout))
		io.Copy(io.Discard, io.LimitReader(tcp, MaxBody))
	}
}

// readError maps a read failure: an incomplete request or a timeout is
// answered 400, a broken connection gets no answer.
func readError(err error) error {
	var ne net.Error
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &ne) && ne.Timeout() {
		return nil
	}
	return errSilent
}

func (h *Handler) handle(ctx context.Context, conn net.Conn) (outcome, error) {
	reader := bufio.NewReaderSize(conn, maxHeader)
	conn.SetReadDeadline(time.Now().Add(requestTimeout))
	header, err := readHeader(reader)
	if err != nil {
		return invalidResult, readError(err)
	}
	if header == nil {
		return invalidResult, nil
	}
	lines := strings.Split(string(header), "\r\n")
	if lines[0] != "POST /v1/results HTTP/1.0" && lines[0] != "POST /v1/results HTTP/1.1" {
		return invalidResult, nil
	}
	fields := map[string]string{}
	for _, line := range lines[1:] {
		if line == "" {
			continue
		}
		name, value, found := strings.Cut(line, ":")
		name = strings.ToLower(name)
		if _, dup := fields[name]; !found || dup {
			return invalidResult, nil
		}
		fields[name] = strings.Trim(value, " \t\n\r\v\f")
	}
	if _, chunked := fields["transfer-encoding"]; chunked {
		return invalidResult, nil
	}
	grant := h.authenticate([]byte(fields["authorization"]))
	if grant == nil {
		h.log.Warn("results request refused", "reason", "worker-authentication-required")
		return outcome{"401 Unauthorized", map[string]string{"error": "worker-authentication-required"}}, nil
	}
	size, ok := contentLength(fields["content-length"])
	if !ok {
		return invalidResult, nil
	}
	conn.SetReadDeadline(time.Now().Add(requestTimeout))
	raw := make([]byte, size)
	if _, err := io.ReadFull(reader, raw); err != nil {
		return invalidResult, readError(err)
	}
	report, err := ladder.Parse(raw)
	if err != nil {
		h.log.Info("round rejected", "worker", grant.worker, "reason", "invalid-result", "err", err)
		return invalidResult, nil
	}
	if report.Worker != grant.worker || !slices.Contains(grant.products, report.Product) {
		h.log.Warn("results request refused", "worker", grant.worker, "reason", "worker-scope",
			"report_worker", report.Worker, "product", report.Product)
		return outcome{"403 Forbidden", map[string]string{"error": "worker-scope"}}, nil
	}
	recordCtx, cancel := context.WithTimeout(ctx, h.recordWait)
	receipt, err := h.store.Record(recordCtx, report)
	cancel()
	switch {
	case errors.Is(err, ladder.ErrConflictingReport):
		h.log.Warn("round conflict", "worker", report.Worker, "product", report.Product, "match", report.Match,
			"round", report.Round)
		return outcome{"409 Conflict", map[string]string{"error": "conflicting-result"}}, nil
	case errors.Is(err, ladder.ErrUnknownAccount):
		h.log.Info("round rejected", "worker", report.Worker, "match", report.Match, "round", report.Round,
			"reason", "unknown-account")
		return outcome{"422 Unprocessable Entity", map[string]string{"error": "unknown-account"}}, nil
	case ladder.IsInvalid(err):
		h.log.Info("round rejected", "worker", report.Worker, "match", report.Match, "round", report.Round,
			"reason", "invalid-result", "err", err)
		return invalidResult, nil
	case err != nil:
		h.log.Error("result store unavailable", "err", err)
		return outcome{"503 Service Unavailable", map[string]string{"error": "result-store-unavailable"}}, nil
	}
	status := "200 OK"
	if receipt.Inserted {
		status = "201 Created"
		h.log.Info("round recorded", "worker", report.Worker, "product", report.Product, "mode", report.Mode,
			"match", report.Match, "round", report.Round, "players", len(report.Players), "ranked", receipt.Credited)
	} else {
		h.log.Debug("round already recorded", "worker", report.Worker, "match", report.Match, "round", report.Round)
	}
	return outcome{status, receiptBody{receipt.Inserted, receipt.Credited}}, nil
}

// readHeader reads through the blank line ending the header, at most
// maxHeader bytes. It returns nil (with a nil error) for an oversized or
// non-ASCII header.
func readHeader(r *bufio.Reader) ([]byte, error) {
	var header []byte
	ascii := true
	for len(header) < maxHeader {
		c, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		ascii = ascii && c < 0x80
		header = append(header, c)
		if bytes.HasSuffix(header, []byte("\r\n\r\n")) {
			if !ascii {
				return nil, nil
			}
			return header, nil
		}
	}
	return nil, nil
}

func contentLength(value string) (int, bool) {
	if value == "" {
		return 0, false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, false
		}
	}
	trimmed := strings.TrimLeft(value, "0")
	if len(trimmed) > 6 {
		return 0, false
	}
	n, _ := strconv.Atoi("0" + trimmed)
	return n, n >= 1 && n <= MaxBody
}

// authenticate compares the Authorization value with every grant in
// constant time.
func (h *Handler) authenticate(authorization []byte) *Grant {
	var found *Grant
	for i := range h.grants {
		want := append([]byte("Bearer "), h.grants[i].secret...)
		if subtle.ConstantTimeCompare(authorization, want) == 1 && found == nil {
			found = &h.grants[i]
		}
	}
	return found
}
