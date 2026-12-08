// Command tubisoft will run the Go port of the Tubisoft game service.
//
// The port is in progress (see docs/go-port.md). Until the lobby services land,
// the production service remains the Python package under src/.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "tubisoft: the Go port does not serve games yet; run the Python service (tubisoft-server)")
	os.Exit(2)
}
