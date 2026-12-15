package cmd

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"cloud/internal/termsafe"
)

// ── commands ────────────────────────────────────────────────────────────────

var vmSSHKeyCmd = &cobra.Command{
	Use:   "ssh-key",
	Short: "SSH keys on a VM",
	Long: `List and remove the SSH public keys recorded on a VM.

A key is given when the VM is created, with "cloud vm create --ssh-key", and
installed on the machine's first boot. A key cannot be added from here
afterwards: the platform has no way to install one on a machine that is
already set up, so add it to ~/.ssh/authorized_keys on the machine yourself.

Removing a key removes it from the record only, not from the machine.`,
	Example: `  cloud vm ssh-key list web
  cloud vm ssh-key remove web key_abc123`,
}

var vmSSHKeyListCmd = &cobra.Command{
	Use:   "list <vm>",
	Short: "List SSH keys on a VM",
	Example: `  cloud vm ssh-key list web
  cloud vm ssh-key list web -o json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.GetOrgsOrgVmsVmSshKeysWithResponse(cmd.Context(), org, args[0], nil)
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		list, err := decoded(res.JSON200)
		if err != nil {
			return err
		}
		return printer.Print(vmSSHKeyRows(list.Items))
	},
}

// errSSHKeyAddRemoved is what `vm ssh-key add` now answers.
const errSSHKeyAddRemoved = "adding an SSH key to a VM that already exists is not supported: " +
	"the platform installs keys only on a machine's first boot, so a key added later was recorded but never reached the machine. " +
	"Give the key when creating the VM (`cloud vm create <name> --image <ref> --ssh-key <path-or-key>`), " +
	"or add it to ~/.ssh/authorized_keys on the machine yourself — with `ssh-copy-id`, or through `cloud vm console <name>`"

// vmSSHKeyAddCmd used to record a key on an existing VM. The platform installs
// keys only on first boot, so the command reported success for a key that
// never reached the machine — it looked like access had been granted when it
// had not. The command is gone until the platform can install a key on a
// running machine.
//
// What is left is a hidden stub, so someone with the old command in their
// fingers or in a script gets the reason and the alternatives rather than
// "unknown command". It takes whatever arguments and flags the old one did
// and sends nothing.
var vmSSHKeyAddCmd = &cobra.Command{
	Use:                "add",
	Hidden:             true,
	Annotations:        map[string]string{annotationArgs: argsNone},
	Args:               cobra.ArbitraryArgs,
	FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true},
	RunE: func(*cobra.Command, []string) error {
		return &UsageError{errors.New(errSSHKeyAddRemoved)}
	},
}

var vmSSHKeyRemoveCmd = &cobra.Command{
	Use:   "remove <vm> <key-id>",
	Short: "Remove an SSH key from a VM",
	Long: `Remove an SSH public key from the VM's record. A key already
installed on the machine stays in ~/.ssh/authorized_keys there until you
remove it on the machine.`,
	Example: `  cloud vm ssh-key remove web key_abc123
  cloud vm ssh-key remove web key_abc123 --yes`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		org, err := requireOrg()
		if err != nil {
			return err
		}
		if err := confirm(cmd, vmSSHKeyRemoveYes, "SSH key", args[1]); err != nil {
			return err
		}
		c, _, err := apiClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteOrgsOrgVmsVmSshKeysKeyIdWithResponse(cmd.Context(), org, args[0], args[1])
		if err != nil {
			return reachErr(err)
		}
		if err := apiErr(res.StatusCode(), res.Body); err != nil {
			return err
		}
		if !flagQuiet {
			fmt.Fprintf(cmd.ErrOrStderr(), "Removed key %s from %s\n", termsafe.String(args[1]), termsafe.String(args[0]))
		}
		return nil
	},
}

func init() {
	_ = vmSSHKeyCmd // registered in vm.go init()
}
