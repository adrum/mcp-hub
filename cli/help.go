package cli

import (
	"strings"
	"sync"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// brandHelp has help name the command and app as the person knows them
// ("butler ai", Butler). It happens when help is first shown, since an app
// mounts the tree under its own command after NewCommand returns.
func (a *app) brandHelp(root *cobra.Command) {
	var once sync.Once
	// Taken before SetHelpFunc, this is cobra's own.
	standard := root.HelpFunc()
	root.SetHelpFunc(func(c *cobra.Command, args []string) {
		once.Do(func() {
			names := strings.NewReplacer("mcp-hub ", a.command()+" ", "MCP Hub", a.AppName)
			var rename func(*cobra.Command)
			rename = func(c *cobra.Command) {
				c.Short, c.Long, c.Example = names.Replace(c.Short), names.Replace(c.Long), names.Replace(c.Example)
				c.LocalFlags().VisitAll(func(f *pflag.Flag) { f.Usage = names.Replace(f.Usage) })
				for _, sub := range c.Commands() {
					rename(sub)
				}
			}
			rename(root)
		})
		standard(c, args)
	})
}
