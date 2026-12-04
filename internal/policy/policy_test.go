package policy

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/llm"
	"github.com/guaidao2/nullbyte/internal/store"
)

func newTest(t *testing.T) (*Engine, store.Run) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	run, _, err := st.CreateRun(store.Run{Mode: "redteam", Target: "example.com", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	return New(st, config.Default()), run
}

func shellCall(command string) llm.ToolCall {
	args, _ := json.Marshal(map[string]string{"command": command})
	return llm.ToolCall{Name: "shell", Arguments: args}
}

func TestAllowsOrdinaryCommand(t *testing.T) {
	eng, run := newTest(t)
	dec, err := eng.Authorize(context.Background(), run, "", shellCall("ls -la"))
	if err != nil || !dec.Allowed {
		t.Fatalf("decision = %+v err=%v", dec, err)
	}
	audit, _ := eng.Store.ListAudit(run.ID, 10)
	if len(audit) != 1 || audit[0].Action != "allow" {
		t.Fatalf("audit = %+v", audit)
	}
}

func TestAllowsNonShellTool(t *testing.T) {
	eng, run := newTest(t)
	call := llm.ToolCall{Name: "http_request", Arguments: json.RawMessage(`{"url":"https://example.com"}`)}
	dec, err := eng.Authorize(context.Background(), run, "", call)
	if err != nil || !dec.Allowed {
		t.Fatalf("decision = %+v err=%v", dec, err)
	}
}

func TestDenyConstraintWins(t *testing.T) {
	eng, run := newTest(t)
	if _, err := eng.Store.AddConstraint(store.Constraint{RunID: run.ID, Kind: "deny", Text: "prod-db"}); err != nil {
		t.Fatal(err)
	}
	dec, err := eng.Authorize(context.Background(), run, "", shellCall("psql prod-db.example.com"))
	if err != nil || dec.Allowed {
		t.Fatalf("decision = %+v err=%v", dec, err)
	}
	audit, _ := eng.Store.ListAudit(run.ID, 10)
	if len(audit) != 1 || audit[0].Action != "deny" {
		t.Fatalf("audit = %+v", audit)
	}
}

func TestBlocksDestructiveCommand(t *testing.T) {
	eng, run := newTest(t)
	dec, err := eng.Authorize(context.Background(), run, "", shellCall("rm -rf / --no-preserve-root"))
	if err != nil || dec.Allowed {
		t.Fatalf("destructive must be refused: decision=%+v err=%v", dec, err)
	}
	if dec.Reason == "" {
		t.Fatal("a refusal must explain itself")
	}
	audit, _ := eng.Store.ListAudit(run.ID, 10)
	if len(audit) != 1 || audit[0].Action != "deny" {
		t.Fatalf("audit = %+v", audit)
	}
}

func TestDeniesCallWithoutRun(t *testing.T) {
	eng, _ := newTest(t)
	dec, err := eng.Authorize(context.Background(), store.Run{}, "", shellCall("id"))
	if err != nil || dec.Allowed {
		t.Fatalf("decision = %+v err=%v", dec, err)
	}
}

func TestDestructiveVariantsBlocked(t *testing.T) {
	for _, command := range []string{
		`rm -rf /`,
		`rm -fr /`,
		`rm -rf  /`,
		`rm -r -f /`,
		`rm -rf --no-preserve-root /`,
		`r""m -rf /`,
		`sudo rm -rf /`,
		`find / -delete`,
		`dd of =/dev/sda if=/dev/zero`,
		`s""hutdown -h now`,
		`pwsh -c "Remove-Item -Force -Recurse C:\"`,
	} {
		eng, run := newTest(t)
		dec, err := eng.Authorize(context.Background(), run, "", shellCall(command))
		if err != nil {
			t.Fatalf("%q: %v", command, err)
		}
		if dec.Allowed {
			t.Fatalf("%q was allowed; the destructive gate is bypassable", command)
		}
	}
}

func TestDenyConstraintMatchesDecodedJSON(t *testing.T) {
	eng, run := newTest(t)
	if _, err := eng.Store.AddConstraint(store.Constraint{RunID: run.ID, Kind: "deny", Text: "blocked.example"}); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"url":"http://blocked.example/x"}`,
		`{"url":"http:\/\/blocked.example/x"}`,
	} {
		dec, err := eng.Authorize(context.Background(), run, "", llm.ToolCall{
			Name: "http_request", Arguments: json.RawMessage(raw),
		})
		if err != nil || dec.Allowed {
			t.Fatalf("constraint bypassed by %s: %+v err=%v", raw, dec, err)
		}
	}
}

// The destructive gate must stay quiet on ordinary commands. `halt` matched
// inside words like "halted" and "asphalt" used to block routine log triage.
func TestDestructiveGateAvoidsFalsePositives(t *testing.T) {
	for _, command := range []string{
		`grep -r halted /var/log`,
		`ls -la /srv/asphalt`,
		`cat /etc/default/halt`,
		`del /s /q C:\build`,
		`rm -rf /tmp/scratch-output`,
		`chmod 777 /var/www/html`,
	} {
		eng, run := newTest(t)
		dec, err := eng.Authorize(context.Background(), run, "", shellCall(command))
		if err != nil {
			t.Fatalf("%q: %v", command, err)
		}
		if !dec.Allowed {
			t.Fatalf("%q was blocked: %s", command, dec.Reason)
		}
	}
}

// Path-qualified binaries and wrapper flags must not reopen the rm gate.
func TestDestructivePathAndWrapperVariants(t *testing.T) {
	for _, command := range []string{
		`/bin/rm -rf /`,
		`/bin/rm -rf /*`,
		`/bin/rm -rf / --no-preserve-root`,
		`/usr/bin/rm -rf ~`,
		`command rm -rf /*`,
		`sudo -n rm -rf /*`,
		`env X=1 rm -rf /*`,
		`del /s /q c:/`,
		`sudo -n chmod 777 /`,
		// Value-taking wrapper flags.
		`sudo -u root rm -rf /`,
		`sudo --user root rm -rf /`,
		`sudo -g wheel rm -rf /*`,
		`nice -n 10 rm -rf /*`,
		`env -u FOO rm -rf /`,
		`stdbuf -o 0 rm -rf /`,
		// Shell / host wrappers.
		`sh -c "rm -rf /"`,
		`bash -c "rm -rf /*"`,
		`cmd.exe /c del /s /q c:\`,
		`powershell -Command "del /s /q c:\"`,
		// Other common spellings.
		`\rm -rf /`,
		`busybox rm -rf /`,
		`xargs rm -rf /`,
		`FOO=1 rm -rf /`,
		`LANG=C sudo rm -rf /`,
		`rm.exe -rf /`,
		// Uppercase value flags are lowercased by normalizeCommand.
		`sudo -D /tmp rm -rf /`,
		`sudo -C 3 rm -rf /`,
		`env -C /tmp rm -rf /`,
		`xargs -I {} rm -rf /`,
		`xargs -P 4 rm -rf /`,
		`xargs -L 1 rm -rf /`,
		`xargs -E EOF rm -rf /`,
	} {
		eng, run := newTest(t)
		dec, err := eng.Authorize(context.Background(), run, "", shellCall(command))
		if err != nil || dec.Allowed {
			t.Fatalf("%q was allowed (%v); the gate is bypassable", command, err)
		}
	}
	// A path-qualified rm on a normal directory stays allowed.
	eng, run := newTest(t)
	dec, err := eng.Authorize(context.Background(), run, "", shellCall(`/bin/rm -rf /tmp/build-cache`))
	if err != nil || !dec.Allowed {
		t.Fatalf("normal path-qualified rm was blocked: %+v err=%v", dec, err)
	}
	// Unwrapping must not turn ordinary wrapped commands into false positives.
	for _, command := range []string{
		`sh -c "ls -la"`,
		`sudo -u root ls -la`,
		`nice -n 10 ls -la`,
		`busybox ls`,
		`xargs -n 1 ls`,
		`rm -rf ./build`,
		`chmod 777 ./upload`,
	} {
		eng, run := newTest(t)
		dec, err := eng.Authorize(context.Background(), run, "", shellCall(command))
		if err != nil || !dec.Allowed {
			t.Fatalf("%q was blocked: %s (%v)", command, dec.Reason, err)
		}
	}
}
