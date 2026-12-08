package storage

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Every behavioral test runs against Memory, and against PostgreSQL when
// TUBISOFT_TEST_DATABASE_URL is set (each in a fresh schema), e.g.
// postgres://postgres:secret@127.0.0.1/postgres?sslmode=disable
// scripts/test-postgres starts a disposable database and sets it.

// testStore adds direct row access, which only tests use.
type testStore interface {
	Store
	testInsert(t *testing.T, nameKey, name string, salt, hash []byte)
	testRow(t *testing.T, nameKey string) (salt, hash []byte, created time.Time, lastLogin *time.Time)
}

func (m *Memory) testInsert(t *testing.T, nameKey, name string, salt, hash []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accounts[nameKey] = &memoryAccount{name: name, salt: salt, hash: hash, createdAt: time.Now()}
}

func (m *Memory) testRow(t *testing.T, nameKey string) ([]byte, []byte, time.Time, *time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.accounts[nameKey]
	if a == nil {
		t.Fatalf("no account %q", nameKey)
	}
	var last *time.Time
	if !a.lastLogin.IsZero() {
		last = &a.lastLogin
	}
	return a.salt, a.hash, a.createdAt, last
}

func (p *Postgres) testInsert(t *testing.T, nameKey, name string, salt, hash []byte) {
	if _, err := p.pool.Exec(context.Background(), `INSERT INTO accounts (name_key, name, salt, password_hash)
		VALUES ($1, $2, $3, $4)`, nameKey, name, salt, hash); err != nil {
		t.Fatal(err)
	}
}

func (p *Postgres) testRow(t *testing.T, nameKey string) (salt, hash []byte, created time.Time, last *time.Time) {
	err := p.pool.QueryRow(context.Background(), `SELECT salt, password_hash, created_at, last_login_at
		FROM accounts WHERE name_key = $1`, nameKey).Scan(&salt, &hash, &created, &last)
	if err != nil {
		t.Fatal(err)
	}
	return
}

// testSchemaURL creates a schema that is dropped when the test ends and returns
// the database URL with its search_path set to it.
func testSchemaURL(t *testing.T) string {
	t.Helper()
	base := os.Getenv("TUBISOFT_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TUBISOFT_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("storage_test_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		conn.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func openTestPostgres(t *testing.T) *Postgres {
	t.Helper()
	p, err := OpenPostgres(context.Background(), testSchemaURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

var accountTests = []struct {
	name string
	run  func(*testing.T, testStore)
}{
	{"SaltedHashesAndLogin", testSaltedHashesAndLogin},
	{"PythonHashVerifies", testPythonHashVerifies},
	{"Validation", testValidation},
	{"UnbindableText", testUnbindableText},
	{"Country", testCountry},
	{"IgnoreList", testIgnoreList},
	{"SearchLookupAndFriends", testSearchLookupAndFriends},
	{"SearchEscapingAndOrder", testSearchEscapingAndOrder},
	{"FriendGroups", testFriendGroups},
	{"ListLimits", testListLimits},
	{"ConcurrentDuplicateCreation", testConcurrentDuplicateCreation},
	{"RouterKey", testRouterKey},
}

func TestMemoryAccounts(t *testing.T) {
	for _, test := range accountTests {
		t.Run(test.name, func(t *testing.T) { test.run(t, NewMemory()) })
	}
}

func TestPostgresAccounts(t *testing.T) {
	testSchemaURL(t) // skips without a database
	for _, test := range accountTests {
		t.Run(test.name, func(t *testing.T) { test.run(t, openTestPostgres(t)) })
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func check[T comparable](t *testing.T, what string, got T, err error, want T) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if got != want {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func checkList[T comparable](t *testing.T, what string, got []T, err error, want ...T) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if got == nil || !slices.Equal(got, want) {
		t.Fatalf("%s = %#v, want %#v", what, got, want)
	}
}

// insertAccounts adds accounts with a dummy hash, skipping scrypt.
func insertAccounts(t *testing.T, s testStore, names ...string) {
	for _, name := range names {
		s.testInsert(t, Fold(name), name, make([]byte, saltSize), make([]byte, hashSize))
	}
}

func testSaltedHashesAndLogin(t *testing.T, s testStore) {
	ctx := context.Background()
	// Synthetic test fixture, never a deployed account.
	ok, err := s.CreateAccount(ctx, "ExampleOne", "fixture-one")
	check(t, "create ExampleOne", ok, err, true)
	ok, err = s.CreateAccount(ctx, "ExampleTwo", "fixture-one")
	check(t, "create ExampleTwo", ok, err, true)
	ok, err = s.CreateAccount(ctx, "exampleone", "fixture-other")
	check(t, "create duplicate", ok, err, false)
	_, _, _, last := s.testRow(t, "exampleone")
	if last != nil {
		t.Fatal("last login set before any login")
	}
	ok, err = s.VerifyAccount(ctx, "EXAMPLEONE", "fixture-one")
	check(t, "verify", ok, err, true)
	ok, err = s.VerifyAccount(ctx, "ExampleOne", "incorrect")
	check(t, "verify wrong password", ok, err, false)
	ok, err = s.VerifyAccount(ctx, "absent", "fixture-one")
	check(t, "verify absent", ok, err, false)
	ok, err = s.VerifyAccount(ctx, "ExampleOne", "fixture-other")
	check(t, "duplicate did not replace the password", ok, err, false)

	salt1, hash1, created, last := s.testRow(t, "exampleone")
	salt2, hash2, _, last2 := s.testRow(t, "exampletwo")
	if bytes.Equal(salt1, salt2) || bytes.Equal(hash1, hash2) {
		t.Fatal("same password produced the same salt or hash")
	}
	if len(salt1) != saltSize || len(hash1) != hashSize {
		t.Fatalf("salt %d bytes, hash %d bytes", len(salt1), len(hash1))
	}
	if !bytes.Equal(hash1, hashPassword("fixture-one", salt1)) {
		t.Fatal("stored hash is not scrypt of the password")
	}
	if time.Since(created) > time.Hour || created.After(time.Now().Add(time.Minute)) {
		t.Fatalf("created_at %v", created)
	}
	if last == nil || time.Since(*last) > time.Hour {
		t.Fatalf("last login %v", last)
	}
	if last2 != nil {
		t.Fatal("failed or absent logins recorded a login")
	}
}

// Generated by the Python service:
// hashlib.scrypt("fixture-pässword".encode(), salt=bytes(range(16)), n=16384, r=8, p=1, dklen=32)
const (
	pythonSalt = "000102030405060708090a0b0c0d0e0f"
	pythonHash = "1517c8397b33821a3418832f1f224a8493925d8448a666ff27cdb9497cd94eba"
)

func TestHashMatchesPython(t *testing.T) {
	salt, _ := hex.DecodeString(pythonSalt)
	if got := hex.EncodeToString(hashPassword("fixture-pässword", salt)); got != pythonHash {
		t.Fatalf("hash %s, Python gives %s", got, pythonHash)
	}
}

func testPythonHashVerifies(t *testing.T, s testStore) {
	ctx := context.Background()
	salt, _ := hex.DecodeString(pythonSalt)
	hash, _ := hex.DecodeString(pythonHash)
	s.testInsert(t, "straße", "Straße", salt, hash) // a legacy key, not Fold's "strasse"
	ok, err := s.VerifyAccount(ctx, "Straße", "fixture-pässword")
	check(t, "verify legacy key spelled as stored", ok, err, false) // Fold gives "strasse"
	s.testInsert(t, "legacyname", "LegacyName", salt, hash)
	ok, err = s.VerifyAccount(ctx, "LEGACYNAME", "fixture-pässword")
	check(t, "verify Python hash", ok, err, true)
	ok, err = s.VerifyAccount(ctx, "LegacyName", "fixture-password")
	check(t, "verify wrong password", ok, err, false)
}

func TestCreationProblem(t *testing.T) {
	long := strings.Repeat("p", 256)
	for _, c := range []struct{ user, pass, want string }{
		{"Example", "fixture", ""},
		{strings.Repeat("u", 16), long, ""},
		{strings.Repeat("ß", 16), strings.Repeat("ß", 256), ""}, // code points, not bytes
		{strings.Repeat("u", 17), "fixture", "username"},
		{"", "fixture", "username"},
		{"tab\tname", "fixture", "username"},
		{"del\x7f", "fixture", "username"},
		{"bad\xff", "fixture", "username"},
		{"Example", "", "password"},
		{"Example", long + "p", "password"},
		{"Example", "new\nline", "password"},
		{"Example", "bad\xc3", "password"},
		{"", "", "username"},
	} {
		if got := CreationProblem(c.user, c.pass); got != c.want {
			t.Errorf("CreationProblem(%q, %d-byte password) = %q, want %q", c.user, len(c.pass), got, c.want)
		}
	}
}

func TestValidCountry(t *testing.T) {
	for code, want := range map[string]bool{"": true, "CA": true, "~ !": true, strings.Repeat("x", 15): true,
		strings.Repeat("x", 16): false, "tab\there": false, "café": false, "a\x7f": false} {
		if ValidCountry(code) != want {
			t.Errorf("ValidCountry(%q) != %v", code, want)
		}
	}
}

func testValidation(t *testing.T, s testStore) {
	ctx := context.Background()
	for _, user := range []string{strings.Repeat("u", 17), "", "a\x00b", "bad\xff"} {
		ok, err := s.CreateAccount(ctx, user, "fixture")
		if ok || !errors.Is(err, ErrInvalidAccount) {
			t.Fatalf("create %q: %v %v", user, ok, err)
		}
	}
	ok, err := s.CreateAccount(ctx, strings.Repeat("ß", 16), "fixture")
	check(t, "create 16 two-byte characters", ok, err, true)
	ok, err = s.VerifyAccount(ctx, strings.Repeat("SS", 16), "fixture")
	check(t, "verify through casefold", ok, err, true)
	// Logins allow names up to 128 characters (accounts predating the 16 limit).
	long := strings.Repeat("l", 128)
	insertAccounts(t, s, long)
	name, found, err := s.FindAccount(ctx, strings.ToUpper(long))
	check(t, "find 128", name, err, long)
	if !found {
		t.Fatal("128-character account not found")
	}
	_, found, err = s.FindAccount(ctx, long+"l")
	check(t, "find 129", found, err, false)
	_, found, err = s.FindAccount(ctx, "")
	check(t, "find empty", found, err, false)
	for _, c := range []struct{ user, pass string }{
		{long + "l", "x"}, {"", "x"}, {"Example", ""}, {"Example", strings.Repeat("p", 257)}, {"a\x01", "x"},
	} {
		ok, err := s.VerifyAccount(ctx, c.user, c.pass)
		check(t, "verify invalid", ok, err, false)
	}
}

// Text PostgreSQL cannot bind (NUL, invalid UTF-8) must read as absent, not fail.
func testUnbindableText(t *testing.T, s testStore) {
	ctx := context.Background()
	insertAccounts(t, s, "ExampleOne", "ExampleTwo")
	for _, bad := range []string{"a\x00b", "bad\xff", "\xc3"} {
		_, found, err := s.FindAccount(ctx, bad)
		check(t, "find", found, err, false)
		ok, err := s.VerifyAccount(ctx, bad, "x")
		check(t, "verify", ok, err, false)
		names, err := s.SearchAccounts(ctx, bad, 20)
		checkList(t, "search", names, err)
		friends, err := s.Friends(ctx, bad)
		checkList(t, "friends", friends, err)
		_, ok, err = s.AddFriend(ctx, "ExampleOne", bad, "")
		check(t, "add friend", ok, err, false)
		_, ok, err = s.AddFriend(ctx, bad, "ExampleOne", "")
		check(t, "add friend as", ok, err, false)
		_, ok, err = s.AddFriend(ctx, "ExampleOne", "ExampleTwo", bad)
		check(t, "add friend group", ok, err, false)
		ok, err = s.RemoveFriend(ctx, "ExampleOne", bad)
		check(t, "remove friend", ok, err, false)
		ignored, err := s.Ignored(ctx, bad)
		checkList(t, "ignored", ignored, err)
		_, ok, err = s.AddIgnored(ctx, bad, "ExampleOne")
		check(t, "add ignored", ok, err, false)
		ok, err = s.RemoveIgnored(ctx, "ExampleOne", bad)
		check(t, "remove ignored", ok, err, false)
		set, err := s.Ignoring(ctx, bad, []string{"ExampleOne"})
		check(t, "ignoring", len(set), err, 0)
		ok, err = s.SetCountry(ctx, bad, "CA")
		check(t, "set country", ok, err, false)
		code, err := s.Country(ctx, bad)
		check(t, "country", code, err, "")
	}
}

func testCountry(t *testing.T, s testStore) {
	ctx := context.Background()
	insertAccounts(t, s, "ExampleOne")
	code, err := s.Country(ctx, "exampleone")
	check(t, "country", code, err, "")
	ok, err := s.SetCountry(ctx, "EXAMPLEONE", "CA")
	check(t, "set CA", ok, err, true)
	code, err = s.Country(ctx, "ExampleOne")
	check(t, "country", code, err, "CA")
	ok, err = s.SetCountry(ctx, "exampleone", "US")
	check(t, "set US", ok, err, true)
	code, err = s.Country(ctx, "exampleone")
	check(t, "country", code, err, "US")
	for _, bad := range []string{strings.Repeat("x", 16), "tab\there", "café"} {
		ok, err = s.SetCountry(ctx, "exampleone", bad)
		check(t, "set bad", ok, err, false)
	}
	ok, err = s.SetCountry(ctx, "missing", "CA")
	check(t, "set missing", ok, err, false)
	ok, err = s.SetCountry(ctx, "missing", "")
	check(t, "clear missing", ok, err, false)
	ok, err = s.SetCountry(ctx, "exampleone", "")
	check(t, "clear", ok, err, true)
	code, err = s.Country(ctx, "exampleone")
	check(t, "country", code, err, "")
	ok, err = s.SetCountry(ctx, "exampleone", "")
	check(t, "clear again", ok, err, true)
}

func testIgnoreList(t *testing.T, s testStore) {
	ctx := context.Background()
	insertAccounts(t, s, "ExampleOne", "ExampleTwo")
	names, err := s.Ignored(ctx, "exampleone")
	checkList(t, "ignored", names, err)
	name, ok, err := s.AddIgnored(ctx, "exampleone", "EXAMPLETWO")
	check(t, "add", name, err, "ExampleTwo")
	name, ok, err = s.AddIgnored(ctx, "exampleone", "exampletwo")
	check(t, "add again", name, err, "ExampleTwo")
	if !ok {
		t.Fatal("re-adding an ignored name failed")
	}
	for _, other := range []string{"ExampleOne", "Missing", "", strings.Repeat("x", 129)} {
		_, ok, err = s.AddIgnored(ctx, "exampleone", other)
		check(t, "add "+other, ok, err, false)
	}
	_, ok, err = s.AddIgnored(ctx, "missing", "ExampleOne")
	check(t, "add by missing owner", ok, err, false)
	names, err = s.Ignored(ctx, "ExampleOne")
	checkList(t, "ignored", names, err, "ExampleTwo")
	set, err := s.Ignoring(ctx, "exampleone", []string{"ExampleTwo", "Other"})
	if err != nil || len(set) != 1 || !set["exampletwo"] {
		t.Fatalf("ignoring %v %v", set, err)
	}
	set, err = s.Ignoring(ctx, "exampletwo", []string{"ExampleOne"})
	if err != nil || set == nil || len(set) != 0 {
		t.Fatalf("ignoring %v %v", set, err)
	}
	ok, err = s.RemoveIgnored(ctx, "exampleone", "ExampleTwo")
	check(t, "remove", ok, err, true)
	ok, err = s.RemoveIgnored(ctx, "exampleone", "ExampleTwo")
	check(t, "remove again", ok, err, false)
	names, err = s.Ignored(ctx, "exampleone")
	checkList(t, "ignored", names, err)
}

func testSearchLookupAndFriends(t *testing.T, s testStore) {
	ctx := context.Background()
	insertAccounts(t, s, "ExampleOne", "ExampleTwo", "Other_3")
	names, err := s.SearchAccounts(ctx, "example", 20)
	checkList(t, "search example", names, err, "ExampleOne", "ExampleTwo")
	names, err = s.SearchAccounts(ctx, "_", 20)
	checkList(t, "search _", names, err, "Other_3")
	names, err = s.SearchAccounts(ctx, "%", 20)
	checkList(t, "search %", names, err)
	name, found, err := s.FindAccount(ctx, "exampletwo")
	check(t, "find", name, err, "ExampleTwo")
	_, found, err = s.FindAccount(ctx, "absent")
	check(t, "find absent", found, err, false)
	name, _, err = s.AddFriend(ctx, "exampleone", "EXAMPLETWO", "group")
	check(t, "add friend", name, err, "ExampleTwo")
	name, _, err = s.AddFriend(ctx, "exampleone", "exampletwo", "other")
	check(t, "regroup friend", name, err, "ExampleTwo")
	for _, c := range []struct{ friend, group string }{{"absent", ""}, {"ExampleOne", ""}, {"Other_3", strings.Repeat("x", 33)}, {"", ""}} {
		_, ok, err := s.AddFriend(ctx, "ExampleOne", c.friend, c.group)
		check(t, "add bad friend "+c.friend, ok, err, false)
	}
	_, ok, err := s.AddFriend(ctx, "missing", "ExampleOne", "")
	check(t, "add by missing owner", ok, err, false)
	friends, err := s.Friends(ctx, "EXAMPLEONE")
	checkList(t, "friends", friends, err, Friend{"ExampleTwo", "other"})
	friends, err = s.Friends(ctx, "ExampleTwo")
	checkList(t, "friends of two", friends, err)
	ok, err = s.RemoveFriend(ctx, "ExampleOne", "exampletwo")
	check(t, "remove", ok, err, true)
	ok, err = s.RemoveFriend(ctx, "ExampleOne", "exampletwo")
	check(t, "remove again", ok, err, false)
	ok, err = s.RemoveFriend(ctx, "ExampleOne", "")
	check(t, "remove empty", ok, err, false)
	friends, err = s.Friends(ctx, "ExampleOne")
	checkList(t, "friends", friends, err)
}

func testSearchEscapingAndOrder(t *testing.T, s testStore) {
	ctx := context.Background()
	// Results sort by folded key in code point order (SQLite's BINARY
	// collation): "a_b" before "axb", and "éclair" after every ASCII key.
	insertAccounts(t, s, "Zed", "back\\slash", "100%", "Éclair", "eclair", "Straße", "a_b", "axb")
	names, err := s.SearchAccounts(ctx, "\\", 20)
	checkList(t, "search backslash", names, err, "back\\slash")
	names, err = s.SearchAccounts(ctx, "0%", 20)
	checkList(t, "search 0%", names, err, "100%")
	names, err = s.SearchAccounts(ctx, "A_", 20)
	checkList(t, "search A_", names, err, "a_b")
	names, err = s.SearchAccounts(ctx, "STRASSE", 20)
	checkList(t, "search folded", names, err, "Straße")
	names, err = s.SearchAccounts(ctx, "ss", 20)
	checkList(t, "search ss", names, err, "Straße")
	names, err = s.SearchAccounts(ctx, "CLAIR", 20)
	checkList(t, "search order", names, err, "eclair", "Éclair")
	names, err = s.SearchAccounts(ctx, "a", -1)
	checkList(t, "search unlimited", names, err, "a_b", "axb", "back\\slash", "eclair", "Straße", "Éclair")
	names, err = s.SearchAccounts(ctx, "a", 2)
	checkList(t, "search limit", names, err, "a_b", "axb")
	names, err = s.SearchAccounts(ctx, "a", 0)
	checkList(t, "search limit 0", names, err)
	for _, bad := range []string{"", strings.Repeat("a", 129), "a\tb", "a\x7f"} {
		names, err = s.SearchAccounts(ctx, bad, 20)
		checkList(t, "search invalid", names, err)
	}
	names, err = s.SearchAccounts(ctx, strings.Repeat("ä", 128), 20)
	checkList(t, "search 128 characters", names, err)
}

func testFriendGroups(t *testing.T, s testStore) {
	ctx := context.Background()
	insertAccounts(t, s, "Owner", "Bravo", "alpha", "Charlie")
	for _, c := range []struct{ friend, group string }{{"bravo", strings.Repeat("g", 32)}, {"ALPHA", "ünïcode"}, {"charlie", ""}} {
		_, ok, err := s.AddFriend(ctx, "owner", c.friend, c.group)
		check(t, "add "+c.friend, ok, err, true)
	}
	for _, group := range []string{"tab\t", "del\x7f", strings.Repeat("ü", 33)} {
		_, ok, err := s.AddFriend(ctx, "owner", "bravo", group)
		check(t, "bad group", ok, err, false)
	}
	friends, err := s.Friends(ctx, "Owner")
	checkList(t, "friends", friends, err,
		Friend{"alpha", "ünïcode"}, Friend{"Bravo", strings.Repeat("g", 32)}, Friend{"Charlie", ""})
}

func testListLimits(t *testing.T, s testStore) {
	ctx := context.Background()
	insertAccounts(t, s, "Owner")
	for i := 0; i <= MaxFriends; i++ {
		insertAccounts(t, s, fmt.Sprintf("Member%03d", i))
	}
	for i := 0; i < MaxFriends; i++ {
		_, ok, err := s.AddFriend(ctx, "owner", fmt.Sprintf("member%03d", i), "")
		check(t, "add friend", ok, err, true)
		_, ok, err = s.AddIgnored(ctx, "owner", fmt.Sprintf("member%03d", i))
		check(t, "add ignored", ok, err, true)
	}
	last := fmt.Sprintf("member%03d", MaxFriends)
	_, ok, err := s.AddFriend(ctx, "owner", last, "")
	check(t, "friend over limit", ok, err, false)
	_, ok, err = s.AddIgnored(ctx, "owner", last)
	check(t, "ignore over limit", ok, err, false)
	// Existing entries can still be updated at the limit.
	_, ok, err = s.AddFriend(ctx, "owner", "member000", "regrouped")
	check(t, "regroup at limit", ok, err, true)
	_, ok, err = s.AddIgnored(ctx, "owner", "member000")
	check(t, "re-ignore at limit", ok, err, true)
	friends, err := s.Friends(ctx, "owner")
	if err != nil || len(friends) != MaxFriends || friends[0] != (Friend{"Member000", "regrouped"}) {
		t.Fatalf("friends %d %v %v", len(friends), friends[:1], err)
	}
	ok, err = s.RemoveFriend(ctx, "owner", "member001")
	check(t, "remove", ok, err, true)
	_, ok, err = s.AddFriend(ctx, "owner", last, "")
	check(t, "friend after removal", ok, err, true)
}

func testConcurrentDuplicateCreation(t *testing.T, s testStore) {
	ctx := context.Background()
	var wg sync.WaitGroup
	results := make([]bool, 4)
	errs := make([]error, 4)
	for i := range results {
		wg.Go(func() { results[i], errs[i] = s.CreateAccount(ctx, "Example", "fixture") })
	}
	wg.Wait()
	created := 0
	for i, ok := range results {
		must(t, errs[i])
		if ok {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("%d concurrent creations succeeded", created)
	}
}

func testRouterKey(t *testing.T, s testStore) {
	ctx := context.Background()
	failure := errors.New("no entropy")
	if _, err := s.RouterKey(ctx, func() ([]byte, error) { return nil, failure }); !errors.Is(err, failure) {
		t.Fatalf("generate error: %v", err)
	}
	var wg sync.WaitGroup
	keys := make([][]byte, 8)
	errs := make([]error, 8)
	for i := range keys {
		wg.Go(func() {
			keys[i], errs[i] = s.RouterKey(ctx, func() ([]byte, error) {
				return fmt.Appendf(nil, "-----BEGIN "+"PRIVATE KEY-----\nkey %d\n-----END PRIVATE KEY-----\n", i), nil
			})
		})
	}
	wg.Wait()
	for i := range keys {
		must(t, errs[i])
		if !bytes.Equal(keys[i], keys[0]) {
			t.Fatalf("concurrent first starts disagree: %q vs %q", keys[i], keys[0])
		}
	}
	again, err := s.RouterKey(ctx, func() ([]byte, error) {
		t.Fatal("generated a second key")
		return nil, nil
	})
	if err != nil || !bytes.Equal(again, keys[0]) {
		t.Fatalf("stored key %q %v", again, err)
	}
}
