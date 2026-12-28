package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// initUsageChecks makes unknown subcommands and invalid --output values fail
// across the whole command tree, and adds --json wherever --output is accepted.
// Call it once, after every command is registered.
func initUsageChecks(root *cobra.Command) {
	root.InitDefaultCompletionCmd()
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		return resolveOutputFlag(cmd)
	}
	// Flags are parsed before args, so `issue lst --output json` would
	// otherwise blame --output instead of the unknown subcommand.
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if cmd.HasSubCommands() && cmd.Flags().NArg() > 0 {
			if argsErr := cmd.ValidateArgs(cmd.Flags().Args()); argsErr != nil {
				return argsErr
			}
		}
		return err
	})
	for _, c := range root.Commands() {
		addUsageChecks(c)
	}
}

func addUsageChecks(cmd *cobra.Command) {
	if cmd.HasSubCommands() {
		if !cmd.Runnable() {
			// Cobra skips Args on commands that cannot run. Bare groups still
			// print help, and DisableFlagsInUseLine keeps that help unchanged
			// (see subHelpTemplate).
			cmd.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
			cmd.DisableFlagsInUseLine = true
			cmd.Args = nil
		}
		if cmd.Args == nil {
			cmd.Args = unknownSubcommand
		}
	}
	if cmd.Flags().Lookup("output") != nil {
		cmd.Flags().Bool("json", false, "Shorthand for --output json")
	}
	for _, c := range cmd.Commands() {
		addUsageChecks(c)
	}
}

// unknownSubcommand is the cobra.PositionalArgs of command groups, where any
// remaining argument is a subcommand Cobra could not find.
func unknownSubcommand(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	msg := fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath())
	cmd.SuggestionsMinimumDistance = 2
	if suggestions := cmd.SuggestionsFor(args[0]); len(suggestions) > 0 {
		msg += "; did you mean: " + strings.Join(suggestions, ", ") + "?"
	}
	return usageError(fmt.Sprintf("%s\nRun '%s --help' for usage.", msg, cmd.CommandPath()))
}

// resolveOutputFlag validates --output and applies the --json shorthand to it.
func resolveOutputFlag(cmd *cobra.Command) error {
	flag := cmd.Flags().Lookup("output")
	if flag == nil {
		return nil
	}
	output, choices := flag.Value.String(), outputChoices(flag.Usage)
	if output != flag.DefValue && !slices.Contains(choices, output) {
		return usageError(fmt.Sprintf("invalid --output %q; valid values: %s", output, strings.Join(choices, ", ")))
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); !asJSON {
		return nil
	}
	if flag.Changed && output != "json" {
		return usageError(fmt.Sprintf("--json conflicts with --output %s", output))
	}
	return cmd.Flags().Set("output", "json")
}

// outputChoices reads the formats a command supports from its --output help
// text, so the help and the validation cannot disagree.
func outputChoices(usage string) []string {
	var choices []string
	for _, format := range []string{"table", "json", "text", "content"} {
		if strings.Contains(usage, format) {
			choices = append(choices, format)
		}
	}
	return choices
}

func usageError(msg string) error {
	return &cli.UserMessageError{Msg: msg, ExitCode: cli.ExitUsage}
}
