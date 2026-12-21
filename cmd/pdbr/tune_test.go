package main

import (
	"io"
	"strings"
	"testing"
)

func TestTuneFlagsRejected(t *testing.T) {
	for args, want := range map[string]string{
		"tune --goal fast":    `unknown goal "fast"`,
		"tune --format yaml":  `--format "yaml": want text or json`,
		"tune --db-cpus -1":   "must not be negative",
		"tune --replicas -2":  "must not be negative",
		"tune extra-argument": "unknown command",
	} {
		cmd := rootCmd()
		cmd.SetArgs(strings.Fields(args))
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", args, err, want)
		}
	}
}

func TestTuneWithoutDatabase(t *testing.T) {
	cmd := rootCmd()
	var out strings.Builder
	cmd.SetArgs([]string{"tune", "--format", "json", "--db-cpus", "8", "--auth.mode", "none", "--roles.switch=false",
		"--database.url", "postgres://nobody@127.0.0.1:1/none?connect_timeout=1"})
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"db_cpus": 8`, `"name": "database.max_conns"`, "the database could not be read"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}
