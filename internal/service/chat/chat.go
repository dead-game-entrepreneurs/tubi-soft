// Package chat is the IRC chat service for Brothers in Arms: Earned in Blood,
// which carries lobby invitations between friends. It serves its own TCP port.
//
// The game's IRC client sits at 0x005dd000-0x005e1000 in MP.SOZ. Each packet
// is one RFC 1459 line in a GS Blowfish payload (the fixed key at 0x00670220)
// after a 2-byte big-endian length (0x0043aaf0). The sender (0x005e03b0) puts
// one line per packet; the reader (0x005e08a0) splits the decrypted bytes on
// CRLF and copies only the trailer's length without a terminator, so every
// server packet ends with a NUL.
//
// The client logs in with NICK (its IRCID, field 0 of the 0x13 player info)
// and USER <SDK version> +i 0 :<username>. Numeric 001 (0x005de900) answers;
// the client sends MODE <nick> +i and joins #LobbyGrp<lobby>.<lobby server>.
// Lobby invitations are private messages to the friend's IRCID; the PRIVMSG
// handler (0x005de460) only accepts those addressed to its own nick. The
// client answers PING itself.
//
// Only players signed in to the friends service, from the same address, may
// log in, and only with their own IRCID. Every later command is checked
// again, and a chat session is closed when its friends session ends
// (friends.SignedOut). Logs carry addresses, nicks and account names, never
// message text (docs/logging.md).
//
// Concurrency: the server's client and channel tables are guarded by the
// runtime's state lock (service.Runtime.Mu), like the friends state they are
// checked against. Network writes go through a bounded per-client queue,
// never under the lock.
package chat

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/friends"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Key is the fixed Blowfish key (0x00670220, created by 0x005e01c0).
var Key = []byte{0x06, 0xe2, 0xc8, 0x46, 0x01, 0x90, 0x55, 0x7c, 0x3c, 0xa1, 0xcd, 0xa3, 0xe3, 0xa1, 0x10, 0x6c}

const (
	ServerName = "tubisoft"
	MaxLine    = 510
	// MaxPacket is a 510-character line with CRLF, padded to eight bytes,
	// plus the trailer.
	MaxPacket         = 514
	MaxText           = 400
	MaxChannels       = 4
	MaxClients        = 256
	WriteBacklogLimit = 64 * 1024
	rateLines         = 30
	rateWindow        = 10 * time.Second
	readTimeout       = 30 * time.Second
	writeTimeout      = 30 * time.Second
)

// PingAfter is the idle time before the server pings; a second idle period
// closes the connection.
var PingAfter = 120 * time.Second

var (
	nickPattern    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,8}$`)
	channelPattern = regexp.MustCompile(`^#[A-Za-z][A-Za-z0-9.]{0,39}$`)
)

// Access is the shared resource policy (internal/app.AccessPolicy, keyed by
// IP string as in internal/server's adapter).
type Access interface {
	// Acquire admits a connection from ip; each true result is paired with
	// one Release.
	Acquire(ip string) bool
	Release(ip string)
	// HashSlot limits concurrent account operations.
	HashSlot(ctx context.Context) (release func(), err error)
}

// EncodePacket is one server line: CRLF and a NUL, encrypted, after a
// big-endian length.
func EncodePacket(line string) []byte {
	if len(line) > MaxLine {
		line = line[:MaxLine]
	}
	payload, err := gs.EncryptPayload(Key, append([]byte(line), '\r', '\n', 0))
	if err != nil {
		panic(err) // bounded input with a valid key
	}
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(payload))), payload...)
}

// DecodePayload decrypts one packet's payload into its non-empty lines.
func DecodePayload(payload []byte) ([]string, error) {
	text, err := gs.DecryptPayload(Key, payload)
	if err != nil {
		return nil, err
	}
	text = []byte(strings.TrimRight(string(text), "\x00"))
	var lines []string
	for _, line := range strings.Split(string(text), "\r\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines, nil
}

// Parse splits a line into its upper-cased command and parameters; a
// trailing parameter after " :" keeps its spaces and colons.
func Parse(line string) (string, []string) {
	if strings.HasPrefix(line, ":") {
		_, line, _ = strings.Cut(line, " ")
	}
	head, trailing, colon := strings.Cut(line, " :")
	words := strings.Fields(head)
	if len(words) == 0 {
		return "", nil
	}
	params := words[1:]
	if colon {
		params = append(params, trailing)
	}
	return strings.ToUpper(words[0]), params
}

// fold is the key for nicks, channels and account names. Lines are raw
// bytes, compared as the router compares names (storage.Fold).
func fold(s string) string { return storage.Fold(s) }

// queue is a client's ordered, bounded send queue. Pushes never block.
type queue struct {
	conn    net.Conn
	mu      sync.Mutex
	cond    *sync.Cond
	packets [][]byte
	size    int
	closed  bool // no more pushes
	abort   bool // drop what is queued
}

func newQueue(conn net.Conn) *queue {
	q := &queue{conn: conn}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// push queues a packet; overflow closes the connection.
func (q *queue) push(packet []byte) (ok, overflow bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false, false
	}
	if q.size+len(packet) > WriteBacklogLimit {
		q.closed, q.abort = true, true
		q.packets = nil
		q.cond.Broadcast()
		q.conn.Close()
		return false, true
	}
	q.packets = append(q.packets, packet)
	q.size += len(packet)
	q.cond.Signal()
	return true, false
}

// close stops further pushes; queued packets are still written, then the
// connection closes.
func (q *queue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *queue) run() {
	defer q.conn.Close()
	for {
		q.mu.Lock()
		for len(q.packets) == 0 && !q.closed {
			q.cond.Wait()
		}
		if q.abort || len(q.packets) == 0 {
			q.mu.Unlock()
			return
		}
		batch := q.packets
		q.packets = nil
		q.mu.Unlock()
		for _, packet := range batch {
			q.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if _, err := q.conn.Write(packet); err != nil {
				q.mu.Lock()
				q.closed, q.abort, q.packets = true, true, nil
				q.mu.Unlock()
				return
			}
			q.mu.Lock()
			q.size -= len(packet)
			q.mu.Unlock()
		}
	}
}

// client is one chat connection. Fields other than out are guarded by the
// state lock.
type client struct {
	out *queue
	// log carries conn, ip and port, and user after login.
	log              *slog.Logger
	peer             string
	nick, user       string
	hasNick, hasUser bool
	registered       bool
	signedOut        bool // chat sign-out logged
	closed           bool // revoked or replaced: stop handling its lines
	channels         map[string]bool
}

func (c *client) prefix() string { return ":" + c.nick + "!" + c.nick + "@" + ServerName }

// Friends is what chat needs from the friends service (friends.Service
// satisfies it). Called with Runtime.Mu held.
type Friends interface {
	// SignedIn reports a friends session for user from address.
	SignedIn(user, address string) bool
	// PlayerInfoID is the player's IRCID, the only nick it may use.
	PlayerInfoID(name string) string
}

var _ Friends = (*friends.Service)(nil)

// Server is one game runtime's chat server.
type Server struct {
	mu      *sync.Mutex // the runtime's state lock
	friends Friends
	store   storage.Accounts
	access  Access
	log     *slog.Logger
	// Guarded by mu.
	clients  map[string]*client
	channels map[string]map[*client]bool
}

// New builds a chat server for rt and subscribes it to friends.SignedOut.
// The ignore list comes from rt.Store (nil skips the check); access may be
// nil.
func New(rt *service.Runtime, friendsService Friends, access Access) *Server {
	log := rt.Log
	if log == nil {
		log = slog.Default()
	}
	s := &Server{mu: &rt.Mu, friends: friendsService, store: rt.Store, access: access, log: log,
		clients: map[string]*client{}, channels: map[string]map[*client]bool{}}
	service.Subscribe(rt, friends.SignedOut, s.revoke)
	return s
}

// Serve accepts connections until ctx ends.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	go func() {
		<-ctx.Done()
		listener.Close()
	}()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		ip := hostOf(conn.RemoteAddr())
		if s.access != nil && !s.access.Acquire(ip) {
			conn.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s.access != nil {
				defer s.access.Release(ip)
			}
			s.ServeConn(ctx, conn)
		}()
	}
}

func hostOf(addr net.Addr) string {
	if tcp, ok := addr.(*net.TCPAddr); ok {
		if v4 := tcp.IP.To4(); v4 != nil {
			return v4.String()
		}
		return tcp.IP.String()
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

// ServeConn handles one chat connection until it closes.
func (s *Server) ServeConn(ctx context.Context, conn net.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-ctx.Done()
		conn.Close()
	}()
	c := &client{out: newQueue(conn), peer: hostOf(conn.RemoteAddr()), channels: map[string]bool{}}
	port := 0
	if tcp, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		port = tcp.Port
	}
	c.log = s.log.With("conn", service.NextConnID(), "ip", c.peer, "port", port)
	opened := time.Now()
	done := make(chan struct{})
	go func() {
		c.out.run()
		close(done)
	}()
	c.log.Info("connection opened", "listener", "chat", "local_port", portOf(conn.LocalAddr()))
	reason := s.readLoop(ctx, conn, c)
	s.mu.Lock()
	s.signOut(c, reason)
	s.depart(c)
	s.mu.Unlock()
	c.out.close()
	select {
	case <-done:
	case <-time.After(writeTimeout):
		conn.Close()
	}
	c.log.Info("connection closed", "reason", reason, "duration_ms", time.Since(opened).Milliseconds())
}

func portOf(addr net.Addr) int {
	if tcp, ok := addr.(*net.TCPAddr); ok {
		return tcp.Port
	}
	return 0
}

// signOut logs a registered client's chat sign-out once; mu held.
func (s *Server) signOut(c *client, reason string) {
	if c.registered && !c.signedOut {
		c.signedOut = true
		c.log.Info("chat sign-out", "reason", reason)
	}
}

func (s *Server) readLoop(ctx context.Context, conn net.Conn, c *client) string {
	reader := bufio.NewReaderSize(conn, 2*MaxPacket)
	var recent []time.Time
	idle := 0
	for {
		conn.SetReadDeadline(time.Now().Add(PingAfter))
		head, err := reader.Peek(2)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() && ctx.Err() == nil {
				idle++
				if idle > 1 {
					return "idle"
				}
				s.send(c, "PING :"+ServerName)
				continue
			}
			return "disconnected"
		}
		idle = 0
		size := int(binary.BigEndian.Uint16(head))
		reader.Discard(2)
		if size < 10 || size > MaxPacket {
			return "packet size"
		}
		payload := make([]byte, size)
		conn.SetReadDeadline(time.Now().Add(readTimeout))
		if _, err := io.ReadFull(reader, payload); err != nil {
			return "disconnected"
		}
		lines, err := DecodePayload(payload)
		if err != nil {
			return "packet"
		}
		now := time.Now()
		kept := recent[:0]
		for _, moment := range recent {
			if moment.After(now.Add(-rateWindow)) {
				kept = append(kept, moment)
			}
		}
		recent = kept
		for range lines {
			recent = append(recent, now)
		}
		if len(recent) > rateLines {
			return "rate"
		}
		for _, line := range lines {
			if len(line) > MaxLine {
				return "line length"
			}
			command, params := Parse(line)
			s.mu.Lock()
			keep := !c.closed && s.dispatch(ctx, c, command, params)
			closed := c.closed
			s.mu.Unlock()
			if closed {
				return "revoked"
			}
			if !keep {
				if command == "" {
					return "empty"
				}
				return strings.ToLower(command)
			}
		}
	}
}

// send queues a line for a client; false when it cannot be delivered.
func (s *Server) send(c *client, line string) bool {
	ok, overflow := c.out.push(EncodePacket(line))
	if overflow {
		c.log.Warn("send backlog exceeded; disconnecting", "kind", "chat", "limit", WriteBacklogLimit)
	}
	return ok
}

// signedIn reports a friends session for user from address; mu held.
func (s *Server) signedIn(user, address string) bool {
	return s.friends.SignedIn(user, address)
}

func commandShape(command string) string {
	if command == "" || len(command) > 10 {
		return "other"
	}
	for i := 0; i < len(command); i++ {
		if command[i] < 'A' || command[i] > 'Z' {
			return "other"
		}
	}
	return command
}

// dispatch handles one line with mu held; false closes the connection.
func (s *Server) dispatch(ctx context.Context, c *client, command string, params []string) bool {
	if c.registered && command != "QUIT" && !s.signedIn(c.user, c.peer) {
		// The friends session ended (or moved) after this chat login.
		s.send(c, "ERROR :Closing link ("+ServerName+": signed out)")
		s.signOut(c, "signed-out")
		return false
	}
	switch command {
	case "PING":
		token := ServerName
		if len(params) > 0 {
			token = params[len(params)-1]
		}
		s.send(c, ":"+ServerName+" PONG "+ServerName+" :"+token)
		return true
	case "PONG", "PASS", "MODE":
		// The client sends MODE <nick> +i after 001; there is nothing to set.
		return true
	case "QUIT":
		return false
	}
	if !c.registered {
		switch {
		case command == "NICK" && len(params) > 0 && !c.hasNick:
			c.nick, c.hasNick = params[0], true
		case command == "USER" && len(params) >= 4 && !c.hasUser:
			c.user, c.hasUser = params[3], true
		default:
			c.log.Debug("chat command before login", "command", commandShape(command))
			return true
		}
		if c.hasNick && c.hasUser {
			return s.register(c)
		}
		return true
	}
	switch {
	case command == "JOIN" && len(params) > 0:
		s.join(c, params[0])
		return true
	case command == "PART" && len(params) > 0:
		message := ""
		if len(params) > 1 {
			message = params[1]
		}
		s.part(c, params[0], message)
		return true
	case command == "PRIVMSG" && len(params) >= 2:
		// A failed ignore-list lookup closes the connection, as the Python
		// service's exception did.
		return s.privateMessage(ctx, c, params[0], params[1])
	}
	c.log.Debug("chat command ignored", "command", commandShape(command), "params", len(params))
	return true
}

func (s *Server) register(c *client) bool {
	expected := ""
	if c.user != "" {
		expected = s.friends.PlayerInfoID(c.user)
	}
	reason := ""
	switch {
	case !nickPattern.MatchString(c.nick):
		reason = "invalid-nick"
	case fold(c.nick) != fold(expected):
		reason = "wrong-nick"
	case !s.signedIn(c.user, c.peer):
		reason = "not-signed-in"
	}
	if reason != "" {
		s.send(c, "ERROR :Closing link ("+ServerName+": not signed in)")
		c.log.Info("chat login refused", "user", c.user, "nick", c.nick, "reason", reason)
		return false
	}
	key := fold(c.nick)
	if previous := s.clients[key]; previous != nil {
		// The same player again (a reconnect): the newer session wins.
		s.signOut(previous, "replaced")
		s.depart(previous)
		previous.closed = true
		previous.out.close()
	} else if len(s.clients) >= MaxClients {
		s.send(c, "ERROR :Closing link ("+ServerName+": full)")
		c.log.Warn("chat login refused", "user", c.user, "nick", c.nick, "reason", "full", "limit", MaxClients)
		return false
	}
	c.registered = true
	s.clients[key] = c
	s.send(c, ":"+ServerName+" 001 "+c.nick+" :Welcome to Tubisoft chat")
	c.log = c.log.With("user", c.user)
	c.log.Info("chat sign-in", "nick", c.nick, "clients", len(s.clients))
	return true
}

func splitTargets(names string) []string {
	list := strings.Split(names, ",")
	return list[:min(len(list), MaxChannels)]
}

func (s *Server) join(c *client, names string) {
	for _, name := range splitTargets(names) {
		if !channelPattern.MatchString(name) {
			c.log.Info("chat join refused", "channel", name, "reason", "invalid-name")
			continue
		}
		key := fold(name)
		if c.channels[key] {
			continue
		}
		if len(c.channels) >= MaxChannels {
			s.send(c, ":"+ServerName+" 405 "+c.nick+" "+name+" :You have joined too many channels")
			c.log.Info("chat join refused", "channel", name, "reason", "too-many-channels")
			continue
		}
		members := s.channels[key]
		if members == nil {
			members = map[*client]bool{}
			s.channels[key] = members
		}
		members[c] = true
		c.channels[key] = true
		for member := range members {
			s.send(member, c.prefix()+" JOIN :"+name)
		}
		c.log.Info("chat channel joined", "channel", name, "members", len(members))
	}
}

func (s *Server) part(c *client, names, message string) {
	for _, name := range splitTargets(names) {
		key := fold(name)
		members := s.channels[key]
		if !members[c] {
			continue
		}
		for member := range members {
			s.send(member, c.prefix()+" PART "+name+" :"+truncate(message, MaxText))
		}
		s.leave(c, key)
		c.log.Info("chat channel left", "channel", name)
	}
}

func (s *Server) leave(c *client, key string) {
	delete(c.channels, key)
	if members := s.channels[key]; members != nil {
		delete(members, c)
		if len(members) == 0 {
			delete(s.channels, key)
		}
	}
}

func truncate(text string, n int) string {
	if len(text) > n {
		return text[:n]
	}
	return text
}

// privateMessage delivers a channel message, or a private one unless the
// recipient ignores the sender. Called with mu held; it is released
// around the ignore-list lookup, whose failure returns false.
func (s *Server) privateMessage(ctx context.Context, c *client, target, text string) bool {
	text = truncate(text, MaxText)
	if strings.HasPrefix(target, "#") {
		members := s.channels[fold(target)]
		delivered := 0
		if members[c] {
			for member := range members {
				if member != c && s.send(member, c.prefix()+" PRIVMSG "+target+" :"+text) {
					delivered++
				}
			}
		}
		c.log.Debug("chat channel message", "channel", target, "recipients", delivered)
		return true
	}
	recipient := s.clients[fold(target)]
	outcome := "offline"
	if recipient != nil && recipient.hasUser && s.signedIn(recipient.user, recipient.peer) {
		ignored, err := s.ignoring(ctx, recipient.user, c.user)
		switch {
		case err != nil:
			c.log.Error("chat ignore list unavailable", "err", err)
			return false
		case ignored:
			// Dropped without telling the sender, as friend messages are.
			outcome = "withheld"
		case s.send(recipient, c.prefix()+" PRIVMSG "+recipient.nick+" :"+text):
			outcome = "delivered"
		}
	}
	if outcome == "offline" {
		s.send(c, ":"+ServerName+" 401 "+c.nick+" "+target+" :No such nick")
	}
	c.log.Debug("chat private message", "to", target, "outcome", outcome)
	return true
}

// ignoring reports whether owner ignores name, with mu released.
func (s *Server) ignoring(ctx context.Context, owner, name string) (bool, error) {
	s.mu.Unlock()
	defer s.mu.Lock()
	if s.store == nil {
		return false, nil
	}
	if s.access != nil {
		release, err := s.access.HashSlot(ctx)
		if err != nil {
			return false, err
		}
		defer release()
	}
	found, err := s.store.Ignoring(ctx, owner, []string{name})
	return found[fold(name)], err
}

// revoke closes the chat sessions of a player whose friends session ended.
// friends.SignedOut delivers it with the state lock held.
func (s *Server) revoke(key string) {
	var revoked []*client
	for _, c := range s.clients {
		if fold(c.user) == key {
			revoked = append(revoked, c)
		}
	}
	for _, c := range revoked {
		s.send(c, "ERROR :Closing link ("+ServerName+": signed out)")
		s.signOut(c, "friends-sign-out")
		s.depart(c)
		c.closed = true
		c.out.close()
	}
}

// depart forgets a client and tells its channels; mu held.
func (s *Server) depart(c *client) {
	if c.registered && s.clients[fold(c.nick)] == c {
		delete(s.clients, fold(c.nick))
	}
	notified := map[*client]bool{}
	for key := range c.channels {
		for member := range s.channels[key] {
			if member != c && !notified[member] {
				s.send(member, c.prefix()+" QUIT :Quit")
				notified[member] = true
			}
		}
		s.leave(c, key)
	}
	c.registered = false
}

// Clients reports the registered chat sessions (for tests and logs).
func (s *Server) Clients() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}
