// Command caps prints the commands that create the cephx users of the plugin: the read-only user for the id given as
// its first argument, and with a second argument the user of the changes (`changes: true`, run.change_user). Each
// writes its keyring readable by root only.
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
	if len(os.Args) > 2 {
		fmt.Println("# WARNING: " + sshrunner.ChangeUserWarning)
	}
	fmt.Println(sshrunner.CreateUserCommand(id))
	if len(os.Args) > 2 {
		fmt.Println(sshrunner.CreateChangeUserCommand(os.Args[2]))
	}
}
