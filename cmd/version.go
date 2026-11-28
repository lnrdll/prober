package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

type buildInfo struct {
	version string
	commit  string
	date    string
}

func currentBuildInfo() buildInfo {
	return buildInfo{
		version: version,
		commit:  commit,
		date:    date,
	}
}

func (b buildInfo) String() string {
	v := b.version
	if v == "" {
		v = "dev"
	}
	if isKnownBuildField(b.commit) && isKnownBuildField(b.date) {
		return fmt.Sprintf("prober %s (%s %s)", v, b.commit, b.date)
	}
	return fmt.Sprintf("prober %s", v)
}

func isKnownBuildField(value string) bool {
	return value != "" && value != "none" && value != "unknown"
}

func newVersionCmd(info buildInfo) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the prober version",
		Run: func(cmd *cobra.Command, args []string) {
			cmd.Println(info.String())
		},
	}
}
