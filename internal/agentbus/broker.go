package agentbus

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

//go:embed assets/*
var assets embed.FS

const Command = "internal-agent-bus"

func directory(root string) string { return filepath.Join(root, "internal", "agent-bus") }

// The broker inherits the exclusive lock. It outlives the dashboard, including
// while a detached agent is working. There is no host port to expose.
func Start(root string) error {
	dir := directory(root)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil
		}
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(context.Background(), exe, Command)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	ready, signal, err := os.Pipe()
	if err != nil {
		return err
	}
	defer ready.Close()
	defer signal.Close()
	cmd.ExtraFiles = []*os.File{lock, signal}
	log, err := os.OpenFile(filepath.Join(dir, "broker.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		return err
	}
	signal.Close()
	go func() {
		if err := cmd.Wait(); err != nil {
			slog.Error("agent bus stopped", "error", err)
		}
	}()
	if err := ready.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	if _, err := io.ReadFull(ready, make([]byte, 1)); err != nil {
		return fmt.Errorf("broker failed to start (see %s): %w", log.Name(), err)
	}
	return nil
}

func Run(root string, roster func() ([]Member, bool, error)) error {
	dir := directory(root)
	lock := os.NewFile(3, "lock")
	if lock == nil {
		return errors.New("missing agent bus lock")
	}
	defer lock.Close()
	info, err := lock.Stat()
	if err != nil {
		return err
	}
	want, err := os.Stat(filepath.Join(dir, "lock"))
	if err != nil || !os.SameFile(info, want) {
		return errors.New("invalid agent bus lock")
	}
	db, err := openStore(dir)
	if err != nil {
		return err
	}
	defer db.Close()
	signal := os.NewFile(4, "ready")
	if signal == nil {
		return errors.New("missing agent bus readiness pipe")
	}
	_, err = signal.Write([]byte{1})
	signal.Close()
	if err != nil {
		return err
	}
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	var members []Member
	var refresh, prune time.Time
	for now := range tick.C {
		if !now.Before(refresh) {
			next, enabled, err := roster()
			refresh = now.Add(time.Second)
			if err != nil {
				members = nil
				refresh = now.Add(5 * time.Second)
				slog.Warn("agent bus roster unavailable", "error", err)
				continue
			}
			if !enabled {
				return nil
			}
			if now.After(prune) {
				if _, err := db.Exec(`DELETE FROM messages WHERE sent < ?`, now.Add(-30*24*time.Hour).UTC().Format(time.RFC3339Nano)); err != nil {
					return err
				}
				prune = now.Add(time.Hour)
			}
			members = next
			for _, m := range members {
				if err := publish(db, dir, m); err != nil {
					slog.Warn("publish bus status", "error", err)
				}
			}
		}
		for _, m := range members {
			if err := process(db, dir, members, m); err != nil {
				slog.Warn("process bus requests", "error", err)
			}
		}
	}
	return nil
}

// Each member receives a read-only asset/status directory and its own writable
// spool. All paths are derived from host identities, never tool arguments.
func Prepare(root string, m Member) (string, string, error) {
	base := filepath.Join(directory(root), m.Key)
	view, spool := filepath.Join(base, "view"), filepath.Join(base, "spool")
	for _, dir := range []string{view, spool} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return "", "", err
		}
	}
	files, err := assets.ReadDir("assets")
	if err != nil {
		return "", "", err
	}
	for _, f := range files {
		data, err := assets.ReadFile("assets/" + f.Name())
		if err != nil {
			return "", "", err
		}
		if err := publishFile(view, filepath.Join(view, f.Name()), data); err != nil {
			return "", "", err
		}
	}
	return view, spool, nil
}

type Snapshot struct {
	Summary string `json:"summary"`
	State   string `json:"state"`
	Unread  int    `json:"unread"`
}

func Status(root string, m Member) Snapshot {
	data, _ := os.ReadFile(filepath.Join(directory(root), m.Key, "view", "status.json"))
	var s Snapshot
	_ = json.Unmarshal(data, &s)
	return s
}

func publish(db *sql.DB, dir string, m Member) error {
	view := filepath.Join(dir, m.Key, "view")
	path := filepath.Join(view, "status.json")
	if err := os.MkdirAll(view, 0700); err != nil {
		return err
	}
	a, err := activity(db, m.Key)
	if err != nil {
		return err
	}
	s := Snapshot{Summary: a.Summary, State: a.State}
	if err := db.QueryRow(`SELECT count(*) FROM messages WHERE recipient=? AND seen=0`, m.Key).Scan(&s.Unread); err != nil {
		return err
	}
	data, _ := json.Marshal(s)
	if old, _ := os.ReadFile(path); string(old) == string(data) {
		return nil
	}
	return publishFile(dir, path, data)
}

// Stage outside writable spools, then replace the directory entry atomically.
func publishFile(dir, path string, data []byte) error {
	f, err := os.CreateTemp(dir, ".publish-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

var wireName = regexp.MustCompile(`^[0-9a-f]{32}\.(req|res)$`)

func process(db *sql.DB, dir string, members []Member, me Member) error {
	spool := filepath.Join(dir, me.Key, "spool")
	entries, err := os.ReadDir(spool)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !wireName.MatchString(name) || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(spool, name)
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if time.Since(info.ModTime()) > time.Minute {
			_ = os.Remove(path)
			continue
		}
		if !strings.HasSuffix(name, ".req") {
			continue
		}
		req, err := consume(path)
		var result any
		if err == nil {
			result, err = execute(db, members, me, req)
		}
		response := map[string]any{"result": result}
		if err != nil {
			// Never pass driver errors or host paths through to the container.
			response = map[string]any{"error": "bus request failed"}
			if errors.Is(err, unavailable) || errors.As(err, new(*inputError)) {
				response["error"] = err.Error()
			} else {
				slog.Warn("bus request failed", "error", err)
			}
		} else {
			for _, m := range members {
				if m.Group == me.Group {
					if err := publish(db, dir, m); err != nil {
						slog.Warn("publish bus status", "error", err)
					}
				}
			}
		}
		data, err := json.Marshal(response)
		if err != nil {
			return err
		}
		return publishFile(dir, strings.TrimSuffix(path, ".req")+".res", data)
	}
	return nil
}

type inputError struct{ message string }

func (e *inputError) Error() string { return e.message }

func consume(path string) (request, error) {
	var req request
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return req, err
	}
	defer f.Close()
	if err := os.Remove(path); err != nil {
		return req, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return req, fmt.Errorf("invalid bus request file")
	}
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil {
		return req, err
	}
	if len(data) > 65536 || json.Unmarshal(data, &req) != nil {
		return req, &inputError{"invalid or oversized request"}
	}
	return req, nil
}
