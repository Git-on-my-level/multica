package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// taskCLIPathEnv names the CLI that tasks run instead of the daemon's own
// executable, such as a wrapper that checks a command before running the real
// CLI. It is read only from the daemon's process environment; self-update,
// self-reload and internal helpers keep using the daemon's own executable.
const taskCLIPathEnv = "MULTICA_TASK_CLI_PATH"

// resolveTaskCLI returns the executable tasks get as MULTICA_CLI_PATH. An
// unusable override is an error, never a fallback to the daemon's executable:
// falling back would silently skip whatever the override enforces.
func resolveTaskCLI() (string, error) {
	path := os.Getenv(taskCLIPathEnv)
	if path == "" {
		return resolveSelfExecutable()
	}
	// Tasks run in their own directories, so a relative path has no fixed meaning.
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s=%q must be an absolute path", taskCLIPathEnv, path)
	}
	resolved, err := exec.LookPath(path)
	if err != nil {
		return "", fmt.Errorf("%s is not a usable executable: %w", taskCLIPathEnv, err)
	}
	return resolved, nil
}

func configureTaskCLIEnvironment(env map[string]string) error {
	cliPath, err := resolveTaskCLI()
	if err != nil {
		return fmt.Errorf("resolve task Multica CLI: %w", err)
	}
	// Login shell startup files can reorder PATH after the provider starts.
	// Keep an explicit executable for the commands in the runtime brief.
	env["MULTICA_CLI_PATH"] = cliPath
	env["PATH"] = filepath.Dir(cliPath) + string(os.PathListSeparator) + os.Getenv("PATH")
	return nil
}
