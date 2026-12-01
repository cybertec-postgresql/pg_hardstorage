package cli

import (
	"fmt"

	"github.com/spf13/pflag"
)

// deprecatedFlagAlias registers oldName as a deprecated alias of the
// already-registered newName: both names set the same value, oldName is
// hidden from --help, and using it prints pflag's deprecation notice on
// stderr ("Flag --old has been deprecated, use --new instead"). Renamed
// flags keep their old spelling working this way, so existing scripts,
// cron lines and operator configs do not break on upgrade.
func deprecatedFlagAlias(fs *pflag.FlagSet, newName, oldName string) {
	f := fs.Lookup(newName)
	if f == nil {
		panic(fmt.Sprintf("deprecatedFlagAlias: --%s is not registered", newName))
	}
	fs.AddFlag(&pflag.Flag{
		Name:        oldName,
		Usage:       f.Usage,
		Value:       f.Value,
		DefValue:    f.DefValue,
		NoOptDefVal: f.NoOptDefVal, // keeps a bare boolean --old working
		Deprecated:  "use --" + newName + " instead",
		Hidden:      true,
	})
}
