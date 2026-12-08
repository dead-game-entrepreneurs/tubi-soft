package titletest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
)

// RequireValues fails the test now unless got equals want under
// gs.EqualValues. require.Equal compares with reflect.DeepEqual, which tells a
// nil Bytes or Items slice from an empty one; the wire does not.
func RequireValues(t testing.TB, want, got []gs.Value, msgAndArgs ...any) {
	t.Helper()
	if !gs.EqualValues(want, got) {
		require.Fail(t, fmt.Sprintf("GS values differ:\nwant: %s\ngot:  %s", servicetest.Show(want), servicetest.Show(got)), msgAndArgs...)
	}
}

// RequireValue is RequireValues for one value.
func RequireValue(t testing.TB, want, got gs.Value, msgAndArgs ...any) {
	t.Helper()
	RequireValues(t, []gs.Value{want}, []gs.Value{got}, msgAndArgs...)
}
