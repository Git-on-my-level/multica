package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

func TestRuntimeAccountsReplacePreservesFactsID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv(cli.TaskConfigRootEnv, "")
	t.Chdir(home)

	cfg := cli.CLIConfig{AccountPools: &cli.AccountPoolsConfig{
		Accounts: map[string][]cli.AccountSpec{
			"claude": {{ID: "personal", ConfigDir: filepath.Join(home, "old"), FactsID: "claude-1"}},
		},
	}}
	if err := cli.SaveCLIConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	cmd.Flags().String("id", "personal", "")
	cmd.Flags().String("config-dir", filepath.Join(home, "new"), "")
	cmd.Flags().String("facts-id", "", "")
	for _, want := range []string{"claude-1", ""} {
		if err := runRuntimeAccountsAdd(cmd, []string{"claude"}); err != nil {
			t.Fatal(err)
		}
		updated, err := cli.LoadCLIConfig()
		if err != nil {
			t.Fatal(err)
		}
		account := updated.AccountPools.Accounts["claude"][0]
		if account.ConfigDir != filepath.Join(home, "new") || account.FactsID != want {
			t.Fatalf("stored account = %+v, want new config dir and facts_id %q", account, want)
		}
		if err := cmd.Flags().Set("facts-id", ""); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRuntimeAccountsThresholdRejectsMalformedAndNaN(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv(cli.TaskConfigRootEnv, "")
	t.Chdir(home)

	for _, raw := range []string{"0.5abc", "NaN", "nan", "+Inf", "0", "-0.1", "1.1", ""} {
		t.Run(raw, func(t *testing.T) {
			cmd := &cobra.Command{}
			out, err := captureStdout(t, func() error {
				return runRuntimeAccountsThreshold(cmd, []string{raw})
			})
			if err == nil {
				t.Fatalf("runRuntimeAccountsThreshold(%q) succeeded, want error", raw)
			}
			if out != "" {
				t.Fatalf("unexpected stdout on failure for %q: %q", raw, out)
			}
		})
	}
}

func TestRuntimeAccountsAddDoesNotPrintSuccessOnSaveFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")
	t.Setenv(cli.TaskConfigRootEnv, "")
	t.Chdir(home)

	cfg := cli.CLIConfig{AccountPools: &cli.AccountPoolsConfig{
		Accounts: map[string][]cli.AccountSpec{
			"claude": {{ID: "existing", ConfigDir: filepath.Join(home, "a"), FactsID: "shared-facts"}},
		},
	}}
	if err := cli.SaveCLIConfig(cfg); err != nil {
		t.Fatal(err)
	}

	cmd := &cobra.Command{}
	cmd.Flags().String("id", "second", "")
	cmd.Flags().String("config-dir", filepath.Join(home, "b"), "")
	cmd.Flags().String("facts-id", "shared-facts", "")

	out, err := captureStdout(t, func() error {
		return runRuntimeAccountsAdd(cmd, []string{"claude"})
	})
	if err == nil || !strings.Contains(err.Error(), "duplicate facts id") {
		t.Fatalf("err = %v, want duplicate facts id error", err)
	}
	if strings.Contains(out, "Added") {
		t.Fatalf("stdout falsely reported success before save failed: %q", out)
	}
}
