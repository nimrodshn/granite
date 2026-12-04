package cmd

import (
	agentcmd "github.com/nimrodshn/granite/cmd/agent"
	"github.com/spf13/cobra"
)

func New() *cobra.Command {
	c := &cobra.Command{Use: "granite",
		Short: "Observe and optimize CPU contention in AI inference", SilenceUsage: true, SilenceErrors: true}
	c.AddCommand(
		demoCmd,
		agentcmd.StandaloneCommand(),
		agentcmd.NodeCommand(),
		controllerCmd,
	)
	return c
}
