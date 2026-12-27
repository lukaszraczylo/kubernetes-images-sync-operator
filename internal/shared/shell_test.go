package shared

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShellQuoteIsInert(t *testing.T) {
	values := []string{
		"", "plain", "with space", "a'b", `a"b`, "$(touch pwned)", "`touch pwned`", "$HOME", "$$", "$(AWS_REGION)",
		"a;touch pwned", "a && touch pwned", "a|touch pwned", "a\ntouch pwned", "'; touch pwned; '", "*", "~", `back\slash`, "-rf",
	}
	dir := t.TempDir()
	for _, value := range values {
		cmd := exec.Command("/bin/bash", "-c", "printf %s "+ShellQuote(value))
		cmd.Dir = dir
		out, err := cmd.Output()
		require.NoError(t, err, value)
		assert.Equal(t, value, string(out))
	}
	_, err := os.Stat(filepath.Join(dir, "pwned"))
	assert.True(t, os.IsNotExist(err))
}

// The kubelet expands $(VAR) and collapses $$ in args before the shell runs.
func TestCreateJobEscapesKubeletExpansion(t *testing.T) {
	script := "echo " + ShellQuote("$(AWS_REGION) $$ $x") + " && true"
	job := CreateJob(JobParams{Name: "j", Commands: []string{script}}, func(struct{}) []string { return nil })
	arg := job.Spec.Template.Spec.Containers[0].Args[2]
	assert.NotContains(t, strings.ReplaceAll(arg, "$$", ""), "$")
	assert.Equal(t, script, strings.ReplaceAll(arg, "$$", "$"))
}
