package cli

// --remove-target is declared on all three commands; the plural
// --remove-targets, which `timetravel cleanup` used to declare, must
// keep working on every one of them.

import (
	"testing"

	"github.com/spf13/cobra"
)

func TestRemoveTargetSpellings_Interchangeable(t *testing.T) {
	for _, tc := range []struct {
		build    func() interface{ ParseFlags([]string) error }
		declared string
		other    string
	}{
		{func() interface{ ParseFlags([]string) error } { return newStandbyDestroyCmd() }, "remove-target", "--remove-targets"},
		{func() interface{ ParseFlags([]string) error } { return newTimeTravelDestroyCmd() }, "remove-target", "--remove-targets"},
		{func() interface{ ParseFlags([]string) error } { return newTimeTravelCleanupCmd() }, "remove-target", "--remove-targets"},
	} {
		c := tc.build()
		if err := c.ParseFlags([]string{tc.other}); err != nil {
			t.Errorf("%T: the sibling spelling %s was rejected: %v", c, tc.other, err)
		}
		if cc, ok := c.(*cobra.Command); ok {
			if f := cc.Flags().Lookup(tc.declared); f == nil || f.Value.String() != "true" {
				t.Errorf("%s: %s did not set --%s", cc.Name(), tc.other, tc.declared)
			}
		}
	}
}

func TestPGConnectionSpelling_WorksOnDeploymentCommands(t *testing.T) {
	// Twenty-odd commands say --pg-connection; deployment add/edit
	// alone said --connection. Both must parse on both.
	for _, build := range []func() *cobra.Command{newDeploymentAddCmd, newDeploymentEditCmd} {
		c := build()
		if err := c.ParseFlags([]string{"--pg-connection", "host=x"}); err != nil {
			t.Errorf("%s: --pg-connection rejected: %v", c.Name(), err)
		}
		if f := c.Flags().Lookup("connection"); f == nil || f.Value.String() != "host=x" {
			t.Errorf("%s: --pg-connection did not land on --connection", c.Name())
		}
	}
}
