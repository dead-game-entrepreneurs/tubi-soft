package gr2

// Trusted GR2 worker advertisements, driven by fresh native-runtime health
// (the Python service's gr2_worker.py). A local gameplay worker rewrites a
// small JSON state file at least every MaxWorkerAge; the registry polls it
// through rooms.Registry.WorkerProvider.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
)

// WorkerSchema is the only accepted worker state schema.
const WorkerSchema = "tubisoft-gr2-worker-v1"

// MaxWorkerAge is how long a worker's last update keeps it advertised.
const MaxWorkerAge = 5 * time.Second

const (
	maxWorkerFile   = 4096
	descriptionSize = 84
)

// MapIDs are the original ST01..ST10 maps; the index is the wire selector.
var MapIDs = [...]string{"st01_map", "st02_map", "st03_map", "st04_map", "st05_map",
	"st06_map", "st07_map", "st08_map", "st09_map", "st10_map"}

type workerMode struct {
	enum uint32
	name string
}

// workerModes are the gameplay modes a worker may advertise.
var workerModes = map[string]workerMode{
	"assault":       {1, "Assault"},
	"onslaught":     {3, "Onslaught"},
	"team-survival": {4, "Team Survival"},
}

// ModeName is a worker mode's display name, or "" for an unsupported mode.
func ModeName(mode string) string { return workerModes[mode].name }

// GameDescription builds the 0x54-byte native game description that
// 0x003e3010 accepts; the endpoint is at 0x4c/0x50.
func GameDescription(address string, port int, template []byte, mapID, mode string) ([]byte, error) {
	ip, err := netip.ParseAddr(address)
	if err != nil || !ip.Is4() {
		return nil, errors.New("invalid worker address")
	}
	return gameDescription(ip, port, template, mapID, mode)
}

func gameDescription(ip netip.Addr, port int, template []byte, mapID, mode string) ([]byte, error) {
	if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLoopback() || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return nil, errors.New("unusable worker address")
	}
	if port < 1 || port > 65535 || len(template) != descriptionSize {
		return nil, errors.New("invalid worker description")
	}
	mapIndex := slices.Index(MapIDs[:], mapID)
	if mapIndex < 0 {
		return nil, errors.New("unknown GR2 map")
	}
	m, ok := workerModes[mode]
	if !ok {
		return nil, errors.New("unsupported GR2 gameplay mode")
	}
	// Original menu compatibility table 0x58bd40 disables 1/3 on ST10; the
	// shipped sandbox has generic Survival starts, no Assault/ONS actors.
	if mapID == "st10_map" && mode != "team-survival" {
		return nil, errors.New("unsupported original GR2 map/mode combination")
	}
	result := slices.Clone(template)
	// Original settings producer 0x478170 uses the ST01..ST10 table at
	// 0x58bbf0. The UI object has a four-byte prefix before this 84-byte
	// description: object +0x24 is wire +0x20, the zero-based map selector.
	// 0x3cf530 updates that same field on dedicated map changes. Native
	// child reader 0x3e3010 consumes +0x2c as the game enum. Keep the legacy
	// Assault +0x30 adjustment; its adjacent field is not established as
	// another mode enum, so other modes preserve the template.
	clear(result[0x10:0x20]) // the join password
	// +0x48 selects peer-hosted discovery when nonzero. The dedicated path is
	// zero; 0x004669a0 otherwise requires an owner membership from 0x003ddeb0.
	binary.LittleEndian.PutUint32(result[0x20:], uint32(mapIndex))
	binary.LittleEndian.PutUint32(result[0x24:], 0)
	binary.LittleEndian.PutUint32(result[0x2c:], m.enum)
	binary.LittleEndian.PutUint32(result[0x48:], 0)
	if mode == "assault" {
		binary.LittleEndian.PutUint32(result[0x30:], 1)
	}
	a := ip.As4()
	copy(result[0x4c:0x50], a[:])
	binary.LittleEndian.PutUint16(result[0x50:], uint16(port))
	return result, nil
}

var runIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

// ReadWorker returns the worker advertised in the state file at path, or nil
// when the file is missing, a symbolic link, oversized, malformed, stopped,
// expired (updated more than MaxWorkerAge before now, or after now) or the
// profile is not GR2 with rooms enabled.
func ReadWorker(path string, profile game.Profile, now time.Time) *rooms.Worker {
	info := profile.Info()
	if info.Slug != "gr2" || !info.SupportsRooms {
		return nil
	}
	raw, ok := readWorkerFile(path)
	if !ok || !utf8.Valid(raw) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value map[string]any
	if err := dec.Decode(&value); err != nil || value == nil {
		return nil
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil
	}
	ready, _ := value["ready"].(bool)
	mapID, _ := value["map"].(string)
	mode, _ := value["mode"].(string)
	_, knownMode := workerModes[mode]
	if value["schema"] != WorkerSchema || !ready || !slices.Contains(MapIDs[:], mapID) || !knownMode {
		return nil
	}
	updated, ok := value["updated"].(json.Number)
	if !ok {
		return nil
	}
	stamp, err := strconv.ParseFloat(string(updated), 64)
	current := float64(now.UnixNano()) / 1e9
	if err != nil || math.IsInf(stamp, 0) || !(current-stamp >= 0 && current-stamp <= MaxWorkerAge.Seconds()) {
		return nil
	}
	runID, _ := value["run_id"].(string)
	if !runIDPattern.MatchString(runID) {
		return nil
	}
	players, ok1 := workerInt(value["players"])
	capacity, ok2 := workerInt(value["capacity"])
	if !ok1 || !ok2 || players < 0 || players > capacity || capacity > 16 || capacity < 1 {
		return nil
	}
	description, ok := value["description"].(string)
	if !ok {
		return nil
	}
	template, ok := fromHex(description)
	if !ok {
		return nil
	}
	ip, ok := workerAddress(value["address"])
	if !ok {
		return nil
	}
	port, ok := workerInt(value["port"])
	if !ok || port < 0 || port > math.MaxInt32 {
		return nil
	}
	payload, err := gameDescription(ip, int(port), template, mapID, mode)
	if err != nil {
		return nil
	}
	address := ip.String()
	spec := game.RoomSpec{
		Name: "Tubisoft GR2 " + workerModes[mode].name, Product: info.Product, GroupType: "6", ParentID: "1",
		Flags: "8", MaxPlayers: strconv.FormatInt(capacity, 10), MaxSpectators: "0",
		Info: payload, AdditionalInfo: payload, GamePort: strconv.FormatInt(port, 10),
		GameVersion: info.GameVersion, SDKVersion: info.SDKVersion, LocalIP: address,
	}
	return &rooms.Worker{Spec: spec, Address: address, RunID: runID, Profile: profile, Players: int(players)}
}

// readWorkerFile reads a regular, non-symlink file of at most maxWorkerFile
// bytes.
func readWorkerFile(path string) ([]byte, bool) {
	st, err := os.Lstat(path)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || st.Size() > maxWorkerFile {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxWorkerFile+1))
	if err != nil || len(raw) > maxWorkerFile {
		return nil, false
	}
	return raw, true
}

// workerInt is Python's type(value) is int: a JSON number without fraction
// or exponent (booleans are not numbers here). Huge values fail.
func workerInt(value any) (int64, bool) {
	num, ok := value.(json.Number)
	if !ok || strings.ContainsAny(string(num), ".eE") {
		return 0, false
	}
	n, err := strconv.ParseInt(string(num), 10, 64)
	return n, err == nil
}

// workerAddress is ipaddress.IPv4Address(value): a strict dotted quad, or an
// integer below 2**32.
func workerAddress(value any) (netip.Addr, bool) {
	switch v := value.(type) {
	case string:
		ip, err := netip.ParseAddr(v)
		return ip, err == nil && ip.Is4()
	case json.Number:
		n, ok := workerInt(v)
		if !ok || n < 0 || n > math.MaxUint32 {
			return netip.Addr{}, false
		}
		var a [4]byte
		binary.BigEndian.PutUint32(a[:], uint32(n))
		return netip.AddrFrom4(a), true
	}
	return netip.Addr{}, false
}

// fromHex is Python's bytes.fromhex: pairs of hex digits, with ASCII
// whitespace allowed before each pair and at the end.
func fromHex(s string) ([]byte, bool) {
	out := make([]byte, 0, len(s)/2)
	for i := 0; ; {
		for i < len(s) && strings.IndexByte(" \t\n\r\v\f", s[i]) >= 0 {
			i++
		}
		if i == len(s) {
			return out, true
		}
		if i+1 >= len(s) {
			return nil, false
		}
		hi, ok1 := hexDigit(s[i])
		lo, ok2 := hexDigit(s[i+1])
		if !ok1 || !ok2 {
			return nil, false
		}
		out = append(out, hi<<4|lo)
		i += 2
	}
}

func hexDigit(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// WorkerProvider returns a rooms.Registry.WorkerProvider that reads the state
// file at path against the wall clock.
func WorkerProvider(path string, profile game.Profile) func() *rooms.Worker {
	return func() *rooms.Worker { return ReadWorker(path, profile, time.Now()) }
}

// PollWorker re-reads the worker every interval (the Python service polled
// every second) until ctx ends, so an expired or restarted worker's room is
// removed and its members told even when no client asks.
func PollWorker(ctx context.Context, state *rooms.State, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		state.Mu.Lock()
		state.Registry.SyncWorker()
		state.Mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
