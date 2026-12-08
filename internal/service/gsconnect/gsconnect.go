// Package gsconnect is GSConnect: it serves gsinit.php, the HTTP request a
// title makes to learn its router, launcher and NAT addresses (the Python
// service's bootstrap.py). Retail PS2 HTTP parsers see the exact response,
// so this is a raw TCP server writing fixed HTTP/1.0 bytes rather than
// net/http.
package gsconnect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// MaxRequest bounds the request head, terminator included.
	MaxRequest  = 8192
	readTimeout = 10 * time.Second
	// writeTimeout bounds a stalled reader; the Python server had none.
	writeTimeout = 10 * time.Second
)

// Server answers gsinit requests for the configured products.
type Server struct {
	products map[string][]byte
	log      *slog.Logger
}

// New serves products, keyed by product code (the dp query value), with each
// title's bootstrap body.
func New(products map[string][]byte, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{products: products, log: log}
}

// Serve accepts connections until ctx is done, then closes ln, waits for open
// requests and returns nil. It returns an accept error other than closure.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	var backoff time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if temporary(err) {
				backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
				time.Sleep(backoff)
				continue
			}
			return err
		}
		backoff = 0
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.handle(conn)
		}()
	}
}

// temporary matches accept errors that a later Accept may not repeat, such
// as running out of file descriptors.
func temporary(err error) bool {
	var t interface {
		Temporary() bool
		Timeout() bool
	}
	return errors.As(err, &t) && (t.Temporary() || t.Timeout())
}

func (s *Server) handle(conn net.Conn) {
	defer conn.Close()
	log := s.log
	if tcp, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		ip := tcp.IP.String()
		if v4 := tcp.IP.To4(); v4 != nil {
			ip = v4.String()
		}
		log = log.With("ip", ip, "port", tcp.Port)
	}
	request, err := readRequest(conn)
	if err != nil {
		log.Debug("bootstrap request closed", "reason", err.Error())
		return
	}
	result, ok := s.respond(request, log)
	if !ok {
		log.Debug("bootstrap request closed", "reason", "malformed target")
		return
	}
	conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := conn.Write(result); err != nil {
		log.Debug("bootstrap request closed", "reason", "write failed")
	}
}

// readRequest reads through the blank line ending the request head.
func readRequest(conn net.Conn) ([]byte, error) {
	conn.SetReadDeadline(time.Now().Add(readTimeout))
	buf := make([]byte, MaxRequest)
	n := 0
	for {
		m, err := conn.Read(buf[n:])
		searchFrom := max(n-3, 0)
		n += m
		if i := bytes.Index(buf[searchFrom:n], []byte("\r\n\r\n")); i >= 0 {
			return buf[:searchFrom+i+4], nil
		}
		if n == len(buf) {
			return nil, errors.New("request too large")
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return nil, errors.New("timeout")
			}
			if err == io.EOF {
				return nil, errors.New("incomplete request")
			}
			return nil, errors.New("read failed")
		}
	}
}

// respond returns the response bytes, or false when the Python server would
// have closed the connection without one (a non-ASCII or unparseable target).
func (s *Server) respond(request []byte, log *slog.Logger) ([]byte, bool) {
	line, _, _ := bytes.Cut(request, []byte("\r\n"))
	parts := bytes.Split(line, []byte(" "))
	if len(parts) != 3 || string(parts[0]) != "GET" {
		return Response([]byte("Bad request\r\n"), "400 Bad Request"), true
	}
	for _, c := range parts[1] {
		if c >= 0x80 {
			return nil, false
		}
	}
	path, query, err := splitTarget(string(parts[1]))
	if err != nil {
		return nil, false
	}
	if path == "/healthz" {
		return Response([]byte("ok\n"), "200 OK"), true
	}
	product := queryValues(query, "dp")
	if path != "/gsinit.php" || len(product) != 1 {
		return notFound(), true
	}
	body, ok := s.products[product[0]]
	if !ok {
		return notFound(), true
	}
	log.Info("gsinit served", "product", product[0])
	return Response(body, "200 OK"), true
}

func notFound() []byte { return Response([]byte("Not found\r\n"), "404 Not Found") }

// Response is the exact HTTP/1.0 response the Python server wrote.
func Response(body []byte, status string) []byte {
	head := fmt.Sprintf("HTTP/1.0 %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", status, len(body))
	return append([]byte(head), body...)
}

var ipvFuture = regexp.MustCompile(`\Av[a-fA-F0-9]+\..+\z`)

// splitTarget returns the path and query urllib.parse.urlsplit (Python 3.13)
// finds in an ASCII request target, or the ValueError it raises.
func splitTarget(url string) (path, query string, err error) {
	url = strings.TrimLeftFunc(url, func(r rune) bool { return r <= ' ' })
	url = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(url)
	if i := strings.IndexByte(url, ':'); i > 0 && isAlpha(url[0]) && isScheme(url[:i]) {
		url = url[i+1:]
	}
	if strings.HasPrefix(url, "//") {
		end := len(url)
		if i := strings.IndexAny(url[2:], "/?#"); i >= 0 {
			end = i + 2
		}
		netloc := url[2:end]
		url = url[end:]
		open, close := strings.Contains(netloc, "["), strings.Contains(netloc, "]")
		if open != close {
			return "", "", errors.New("invalid IPv6 URL")
		}
		if open {
			_, host, _ := strings.Cut(netloc, "[")
			host, _, _ = strings.Cut(host, "]")
			if err := checkBracketedHost(host); err != nil {
				return "", "", err
			}
		}
	}
	url, _, _ = strings.Cut(url, "#")
	path, query, _ = strings.Cut(url, "?")
	return path, query, nil
}

func checkBracketedHost(host string) error {
	if strings.HasPrefix(host, "v") {
		if !ipvFuture.MatchString(host) {
			return errors.New("IPvFuture address is invalid")
		}
		return nil
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	if addr.Is4() {
		return errors.New("an IPv4 address cannot be in brackets")
	}
	return nil
}

func isAlpha(c byte) bool { return 'a' <= c|0x20 && c|0x20 <= 'z' }

func isScheme(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isAlpha(c) && !('0' <= c && c <= '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// queryValues returns key's values as urllib.parse.parse_qs finds them with
// its defaults: '&'-separated, items without '=' or with an empty value
// dropped, '+' as space and percent-escapes decoded in names and values.
func queryValues(query, key string) []string {
	var values []string
	for _, item := range strings.Split(query, "&") {
		name, value, ok := strings.Cut(item, "=")
		if !ok || value == "" {
			continue
		}
		if unquote(name) == key {
			values = append(values, unquote(value))
		}
	}
	return values
}

// unquote decodes '+' and valid %XX escapes, leaving other '%' as is.
func unquote(s string) string {
	s = strings.ReplaceAll(s, "+", " ")
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			b.WriteByte(unhex(s[i+1])<<4 | unhex(s[i+2]))
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c|0x20 && c|0x20 <= 'f'
}

func unhex(c byte) byte {
	if c <= '9' {
		return c - '0'
	}
	return c | 0x20 - 'a' + 10
}

// Healthcheck requests /healthz from addr and expects 200 with body "ok\n".
func Healthcheck(addr string, timeout time.Duration) error {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))
	if _, err := io.WriteString(conn, "GET /healthz HTTP/1.0\r\n\r\n"); err != nil {
		return err
	}
	response, err := io.ReadAll(io.LimitReader(conn, MaxRequest))
	if err != nil {
		return err
	}
	head, body, ok := bytes.Cut(response, []byte("\r\n\r\n"))
	status, _, _ := bytes.Cut(head, []byte("\r\n"))
	if fields := bytes.Fields(status); !ok || len(fields) < 2 || string(fields[1]) != "200" {
		return fmt.Errorf("healthcheck: unexpected status %q", status)
	}
	if string(body) != "ok\n" {
		return fmt.Errorf("healthcheck: unexpected body %q", body)
	}
	return nil
}
