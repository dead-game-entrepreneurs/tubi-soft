package gsconnect

import (
	"strconv"
	"strings"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
)

// Body is a title's gsinit.php body, keyed in game.Info.BootstrapKeys order;
// see docs/services/gsconnect.md#the-bootstrap-body.
func Body(info *game.Info, address string, routerPort, launcherPort int, natAddress string, natPort, chatPort int) []byte {
	keys := info.BootstrapKeys
	if keys == nil {
		keys = game.DefaultBootstrapKeys
	}
	values := []string{address, strconv.Itoa(routerPort), strconv.Itoa(launcherPort)}
	if natAddress != "" && natPort != 0 {
		values = append(values, natAddress, strconv.Itoa(natPort))
		if chatPort != 0 {
			values = append(values, address, strconv.Itoa(chatPort))
		}
	}
	var lines []string
	if info.BootstrapSection != "" {
		lines = append(lines, "["+info.BootstrapSection+"]")
	}
	for i, value := range values {
		if i >= len(keys) {
			break
		}
		lines = append(lines, keys[i]+"="+value)
	}
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}
