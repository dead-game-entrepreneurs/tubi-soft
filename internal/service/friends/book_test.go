package friends

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

func TestALoadAfterTheLastReleaseCachesNothing(t *testing.T) {
	b := NewLists()
	b.acquire("owner")
	require.NoError(t, b.serialize("owner", func() error {
		// The channel's connection signs out while its list is read.
		b.release("owner")
		b.load("owner", []storage.Friend{{Name: "FriendFixture", Group: "group"}})
		return nil
	}))
	_, ok := b.friend("owner", "friendfixture")
	require.False(t, ok, "list cached after the last release")
	require.Empty(t, b.accounts)
}
