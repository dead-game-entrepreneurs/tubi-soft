package gsconnect

import (
	"strconv"
	"strings"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
)

// Body is a title's gsinit.php body: the router address and port, the
// launcher port, then the NAT address and port when both are set, then the
// chat (IRC) address and port when chatPort is also set, as key=value lines under
// the title's optional INI section, in its key dialect (Info.BootstrapKeys,
// or game.DefaultBootstrapKeys). Values without a key are left out.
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
