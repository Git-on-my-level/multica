package main

import (
	"bytes"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// TestUsageHelperProcess runs the real CLI entry point for runUsageCLI.
func TestUsageHelperProcess(t *testing.T) {
	if os.Getenv("MULTICA_TEST_USAGE_HELPER") != "1" {
		t.Skip("helper process")
	}
	os.Args = append([]string{"multica"}, os.Args[slices.Index(os.Args, "--")+1:]...)
	main()
	os.Exit(0)
}

func runUsageCLI(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestUsageHelperProcess$", "--"}, args...)...)
	home := t.TempDir()
	cmd.Env = append(os.Environ(), "MULTICA_TEST_USAGE_HELPER=1", "HOME="+home, "USERPROFILE="+home, "MULTICA_DEBUG=")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			t.Fatal(err)
		}
	}
	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

func TestUsageErrorsExitNonZero(t *testing.T) {
	for _, tc := range []struct {
		args string
		want []string
	}{
		{"issue finish NOSUCH-1", []string{`unknown command "finish" for "multica issue"`}},
		{"issue lst", []string{`unknown command "lst"`, "did you mean: get, list?"}},
		{"issue lst --output json", []string{`unknown command "lst"`, "did you mean: get, list?"}},
		{"agent bogus", []string{`unknown command "bogus" for "multica agent"`}},
		{"issue comment bogus", []string{`unknown command "bogus" for "multica issue comment"`}},
		{"setup bogus", []string{`unknown command "bogus" for "multica setup"`}},
		{"issue list --output bogus", []string{`invalid --output "bogus"`, "table, json"}},
		{"issue list --json --output table", []string{"--json conflicts with --output table"}},
		{"version --output table", []string{`invalid --output "table"`, "json, text"}},
	} {
		t.Run(tc.args, func(t *testing.T) {
			stdout, stderr, code := runUsageCLI(t, strings.Fields(tc.args)...)
			if code != cli.ExitUsage || stdout != "" {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
			for _, want := range tc.want {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr = %q, want %q", stderr, want)
				}
			}
		})
	}
}

func TestUsageChecksKeepValidInvocations(t *testing.T) {
	wantJSON, _, code := runUsageCLI(t, "version", "--output", "json")
	if code != 0 || !strings.HasPrefix(wantJSON, "{") {
		t.Fatalf("version --output json: exit = %d, stdout = %q", code, wantJSON)
	}
	if got, _, code := runUsageCLI(t, "version", "--json"); code != 0 || got != wantJSON {
		t.Errorf("version --json: exit = %d, stdout = %q, want %q", code, got, wantJSON)
	}
	if got, _, code := runUsageCLI(t, "version", "--json=false"); code != 0 || strings.HasPrefix(got, "{") {
		t.Errorf("version --json=false: exit = %d, stdout = %q", code, got)
	}
	if got, _, code := runUsageCLI(t, "issue"); code != 0 || !strings.Contains(got, "COMMANDS") {
		t.Errorf("bare group: exit = %d, stdout = %q", code, got)
	}
	if got, _, code := runUsageCLI(t, "--help"); code != 0 || strings.Contains(got, "event:") {
		t.Errorf("root help lists the retired event command: exit = %d, stdout = %q", code, got)
	}
	if got, _, code := runUsageCLI(t, "event", "--help"); code != 0 || !strings.Contains(got, "multica event") {
		t.Errorf("event --help: exit = %d, stdout = %q", code, got)
	}
}

// Validation reads its choices from each flag's help text, so that text must
// name json and the default.
func TestOutputFlagsDocumentTheirChoices(t *testing.T) {
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		if flag := cmd.Flags().Lookup("output"); flag != nil {
			choices := outputChoices(flag.Usage)
			if !slices.Contains(choices, "json") || (flag.DefValue != "" && !slices.Contains(choices, flag.DefValue)) {
				t.Errorf("%s: --output help %q must name json and the default %q", cmd.CommandPath(), flag.Usage, flag.DefValue)
			}
		}
		for _, c := range cmd.Commands() {
			walk(c)
		}
	}
	walk(rootCmd)
}
