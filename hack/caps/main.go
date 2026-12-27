// Command caps prints the command that creates the read-only cephx user of the plugin, for the id given as its argument.
package main

import (
	"fmt"
	"os"

	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
)

func main() {
	id := "omniview"
	if len(os.Args) > 1 {
		id = os.Args[1]
	}
	fmt.Println(sshrunner.CreateUserCommand(id))
}
