// Package cmd defines the prober command-line interface.
package cmd

import (
	"github.com/lnrdll/prober/internal/prober"
	"github.com/spf13/cobra"
)

// NewRootCmd builds the prober command tree. Every call returns new commands
// with their own flag values, so invocations share no configuration.
func NewRootCmd() *cobra.Command {
	return newRootCmd(currentBuildInfo())
}

func newRootCmd(info buildInfo, opts ...prober.Option) *cobra.Command {
	root := &cobra.Command{
		Use:           "prober",
		Short:         "Probe HTTP(S) targets from a YAML manifest.",
		SilenceErrors: true,
		SilenceUsage:  true,
	}
	root.AddCommand(newRunCmd(opts...), newLintCmd(), newVersionCmd(info))
	return root
}

func addConfigFlag(command *cobra.Command, target *string) {
	command.Flags().StringVarP(target, "config", "c", "", "Path to the target manifest YAML file")
	_ = command.MarkFlagRequired("config") // "config" was just registered above
}
