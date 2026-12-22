package agentbus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

var team = []Member{
	{ID: "api", Key: "a", Group: "demo"}, {ID: "web", Key: "b", Group: "demo"},
	{ID: "third", Key: "c", Group: "demo"}, {ID: "other", Key: "d", Group: "private"},
}

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == Command {
		root := os.Getenv("TEST_AGENT_BUS_ROOT")
		err := Run(root, func() ([]Member, bool, error) {
			_, err := os.Stat(filepath.Join(root, "stop"))
			return team, errors.Is(err, os.ErrNotExist), nil
		})
		if err != nil {
			panic(err)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestNotifyOverMCP(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires Node to run the workspace adapters")
	}
	root := t.TempDir()
	t.Setenv("TEST_AGENT_BUS_ROOT", root)
	for _, m := range team {
		if _, _, err := Prepare(root, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := Start(root); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.WriteFile(filepath.Join(root, "stop"), nil, 0600); err != nil {
			t.Error(err)
		}
		// Wait for the process to release its exclusive lock before deleting the DB.
		waitForStop(t, root)
	}()
	run := func(member int, script string, input string, args ...string) string {
		t.Helper()
		dir := filepath.Join(directory(root), team[member].Key)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, append([]string{filepath.Join(dir, "view", script)}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v %s", script, err, out)
		}
		return string(out)
	}
	call := func(member int, tool string, args string, wantError bool) string {
		t.Helper()
		line := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bus_%s","arguments":%s}}`, tool, args)
		out := run(member, "mcp.mjs", line+"\n", filepath.Join(directory(root), team[member].Key, "spool"))
		var msg struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal([]byte(out), &msg); err != nil || len(msg.Result.Content) != 1 || msg.Result.IsError != wantError {
			t.Fatalf("%s: %s (%v)", tool, out, err)
		}
		return msg.Result.Content[0].Text
	}
	call(0, "update_status", `{"summary":"Writing API docs","state":"working","tags":["docs"]}`, false)
	if out := call(1, "list_agents", `{}`, false); !strings.Contains(out, "Writing API docs") || strings.Contains(out, "other") {
		t.Fatal(out)
	}
	call(0, "send_message", `{"to":"other","subject":"hi","body":"no"}`, true)
	sent := call(0, "send_message", `{"from":"other","to":"web","subject":"private subject","body":"private text"}`, false)
	var message Message
	if err := json.Unmarshal([]byte(sent), &message); err != nil || message.ID == "" {
		t.Fatal(sent)
	}
	for _, event := range []string{"UserPromptSubmit", "PostToolUse"} {
		notice := run(1, "hook.mjs", "{}", event)
		if !strings.Contains(notice, "1 unread") || strings.Contains(notice, "private") {
			t.Fatal(notice)
		}
	}
	plugin := exec.CommandContext(t.Context(), node, "--input-type=module", "-e", `import init from './opencode.mjs';const hooks=await init(); const out={system:[]}; await hooks['experimental.chat.system.transform']({},out);console.log(out.system.join(' '))`)
	plugin.Dir = filepath.Join(directory(root), team[1].Key, "view")
	if notice, err := plugin.CombinedOutput(); err != nil || !strings.Contains(string(notice), "1 unread") || strings.Contains(string(notice), "private") {
		t.Fatalf("OpenCode Notify: %v %s", err, notice)
	}
	if s := Status(root, team[1]); s.Unread != 1 {
		t.Fatal(s)
	}
	thread := fmt.Sprintf(`{"threadId":%q}`, message.Thread)
	call(2, "get_thread", thread, true)
	reply := fmt.Sprintf(`{"messageId":%q,"body":"thanks"}`, message.ID)
	call(2, "reply", reply, true)
	call(2, "acknowledge", reply, true)
	if out := call(1, "read_messages", `{}`, false); !strings.Contains(out, `"from":"api"`) || !strings.Contains(out, "private text") {
		t.Fatal(out)
	}
	if notice := run(1, "hook.mjs", "{}", "PostToolUse"); notice != "" {
		t.Fatal(notice)
	}
	call(1, "acknowledge", reply, false)
	call(1, "reply", reply, false)
	if out := call(0, "get_thread", thread, false); !strings.Contains(out, "thanks") || !strings.Contains(out, `"acknowledged":true`) {
		t.Fatal(out)
	}
}

func waitForStop(t *testing.T, root string) {
	f, err := os.Open(filepath.Join(directory(root), "lock"))
	if err != nil {
		t.Error(err)
		return
	}
	defer f.Close()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("broker did not exit after disabling the bus")
}

func TestDurableInbox(t *testing.T) {
	dir := t.TempDir()
	db, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	send := request{Name: "bus_send_message"}
	send.Arguments.To = "web"
	send.Arguments.Subject = "test"
	send.Arguments.Body = "message"
	for i := 0; i < 2; i++ {
		if _, err := execute(db, team, team[0], send); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	db, err = openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	read := request{Name: "bus_read_messages"}
	read.Arguments.Limit = 1
	for _, want := range []int{1, 1, 0} {
		result, err := execute(db, team, team[1], read)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(result.(map[string]any)["messages"].([]Message)); got != want {
			t.Fatalf("got %d messages; want %d", got, want)
		}
	}
}
