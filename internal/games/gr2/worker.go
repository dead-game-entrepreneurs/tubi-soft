package gr2

// Trusted GR2 worker advertisements: a JSON state file the worker rewrites at least every
// MaxWorkerAge, reread each second. See docs/games/gr2/workers.md#worker-state-contract.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/game"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/lobby"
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
	// +0x20 is the map selector (0x478170), +0x2c the mode enum (0x3e3010); +0x30 changes only for
	// Assault. See docs/games/gr2/workers.md#map-updates-on-an-existing-worker.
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

// ReadWorker returns the worker advertised in the state file at path as a dedicated room of info's
// product, or nil if it is missing, a symlink, oversized, malformed, stopped or not fresh.
func ReadWorker(path string, info game.Info, now time.Time) *lobby.Dedicated {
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
	spec := lobby.RoomSpec{
		Name: "Tubisoft GR2 " + workerModes[mode].name, Product: info.Product, GroupType: "6", ParentID: "1",
		Flags: "8", MaxPlayers: strconv.FormatInt(capacity, 10), MaxSpectators: "0",
		Info: payload, AdditionalInfo: payload, GamePort: strconv.FormatInt(port, 10),
		GameVersion: info.GameVersion, SDKVersion: info.SDKVersion, LocalIP: address,
	}
	return &lobby.Dedicated{Spec: spec, Address: address, RunID: runID, Players: int(players)}
}

// readWorkerFile reads a regular, non-symlink file of at most maxWorkerFile
// bytes. A FIFO or device is refused without blocking in open.
func readWorkerFile(path string) ([]byte, bool) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxWorkerFile {
		return nil, false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !opened.Mode().IsRegular() || !os.SameFile(st, opened) {
		return nil, false
	}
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

// WorkerProvider returns a lobby.Options.Dedicated provider that reads the
// state file at path against the wall clock.
func WorkerProvider(path string, info game.Info) func() *lobby.Dedicated {
	return func() *lobby.Dedicated { return ReadWorker(path, info, time.Now()) }
}

// gr2Modes are the mode enum's names at description +0x2c (reader 0x3e3010).
var gr2Modes = map[uint32]string{1: "Assault", 3: "Onslaught", 4: "Team Survival"}

// RoomStats reads the map selector (+0x20) and mode enum (+0x2c) of a worker room's description.
// See docs/games/gr2/workers.md#stats.
func (c *LobbyCodec) RoomStats(room *lobby.Room) lobby.RoomStats {
	if len(room.Info) != descriptionSize {
		return lobby.RoomStats{}
	}
	out := lobby.RoomStats{}
	if selector := binary.LittleEndian.Uint32(room.Info[0x20:]); selector < uint32(len(MapIDs)) {
		out.Map = fmt.Sprintf("ST%02d", selector+1)
	} else {
		out.Map = "map " + strconv.FormatUint(uint64(selector), 10)
	}
	mode := binary.LittleEndian.Uint32(room.Info[0x2c:])
	if out.GameType = gr2Modes[mode]; out.GameType == "" {
		out.GameType = "mode " + strconv.FormatUint(uint64(mode), 10)
	}
	return out
}
