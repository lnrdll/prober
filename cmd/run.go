package cmd

import (
	"errors"
	"fmt"

	"github.com/lnrdll/prober/internal/output"
	"github.com/lnrdll/prober/internal/prober"

	"github.com/spf13/cobra"
)

type runOptions struct {
	configPath          string
	failOnTargetFailure bool
	outputs             *output.Flags
}

func newRunCmd(proberOpts ...prober.Option) *cobra.Command {
	opts := &runOptions{}
	runCmd := &cobra.Command{
		Use:   "run",
		Short: "Run probes from a target manifest.",
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := prober.Prepare(opts.configPath)
			if err != nil {
				return err
			}

			outputs, err := opts.outputs.Open(cmd.OutOrStdout())
			if err != nil {
				return err
			}

			summary := prober.Execute(cmd.Context(), plan, outputs.Publish, proberOpts...)
			outputErr := outputs.Finish(summary)

			var targetErr error
			if opts.failOnTargetFailure && summary.Failed > 0 {
				targetErr = fmt.Errorf("%d target(s) failed", summary.Failed)
			}

			return errors.Join(outputErr, targetErr)
		},
	}

	addConfigFlag(runCmd, &opts.configPath)
	runCmd.Flags().BoolVar(&opts.failOnTargetFailure, "fail-on-target-failure", false, "Exit non-zero when any target fails")
	opts.outputs = output.BindFlags(runCmd.Flags())
	return runCmd
}
