package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// ZotContainer is the name of the workspace's zot container.
func ZotContainer(w *workspace.Workspace) string {
	return "thyra-zot-" + clusterdir.ClusterName(w)
}

// Zot is a container that Thyra runs zot in on this machine, for this checkout or another one.
type Zot struct {
	Name string
	// Dir is the .thyra/zot folder that it runs with, and Port what it listens on here.
	Dir, Port string
}

// Zots are the containers on this machine that Thyra runs zot in.
func Zots(engine string) ([]Zot, error) {
	out, err := exec.Command(engine, "ps", "-a", "--filter", "name=thyra-zot-", "--format", "{{.Names}}").Output()
	if err != nil {
		return nil, fmt.Errorf("%s ps: %w", engine, err)
	}

	names := strings.Fields(string(out))
	if len(names) == 0 {
		return nil, nil
	}

	if out, err = exec.Command(engine, append([]string{"container", "inspect"}, names...)...).Output(); err != nil {
		return nil, fmt.Errorf("%s inspect: %w", engine, err)
	}

	return parseZots(out)
}

// parseZots reads what podman inspect or docker inspect says about the containers.
func parseZots(data []byte) ([]Zot, error) {
	var containers []struct {
		Name       string
		HostConfig struct {
			Binds        []string
			PortBindings map[string][]struct{ HostPort string }
		}
	}

	if err := json.Unmarshal(data, &containers); err != nil {
		return nil, err
	}

	var zots []Zot

	for _, c := range containers {
		z := Zot{Name: strings.TrimPrefix(c.Name, "/")} // docker has the slash

		for _, b := range c.HostConfig.Binds {
			if dir, _, ok := strings.Cut(b, ":"+zot.ConfigDir+":"); ok {
				z.Dir = dir
			}
		}

		for _, ports := range c.HostConfig.PortBindings {
			for _, p := range ports {
				z.Port = p.HostPort
			}
		}

		zots = append(zots, z)
	}

	return zots, nil
}

// Of reports whether it's the workspace's own. The name doesn't say so: it has the cluster's, which
// another checkout may share, and a branch without cluster.yaml doesn't have.
func (z Zot) Of(w *workspace.Workspace) bool {
	dir := w.File(workspace.ZotDir)
	if z.Dir == dir {
		return true
	}

	a, errA := os.Stat(z.Dir)
	b, errB := os.Stat(dir)

	return errA == nil && errB == nil && os.SameFile(a, b)
}

// InTheWay reports whether it isn't the workspace's own, but has the name or the address of it.
func (z Zot) InTheWay(w *workspace.Workspace) bool {
	if z.Of(w) || w.Context.Spec.Zot == nil {
		return false
	}

	on, port, err := zot.SplitAddress(w.Context.Spec.Zot.Address)

	return z.Name == ZotContainer(w) || err == nil && z.Port == port && host.IsLocal(on)
}

// container is the name of the workspace's zot container: the one that is there, or else what we'd call it.
func container(engine string, w *workspace.Workspace) string {
	zots, _ := Zots(engine) // without it, the name is the best guess
	for _, z := range zots {
		if z.Of(w) {
			return z.Name
		}
	}

	return ZotContainer(w)
}

// StartZot runs zot here with podman or docker, replacing a container from before, and
// waits until it answers with the machines' login.
func StartZot(ctx context.Context, w *workspace.Workspace) error {
	engine, err := imager.Engine()
	if err != nil {
		return err
	}

	_, port, err := zot.SplitAddress(w.Context.Spec.Zot.Address)
	if err != nil {
		return err
	}

	dir := w.File(workspace.ZotDir)
	name := ZotContainer(w)

	// A backup doesn't have zot's images, and Docker would make their folder as root.
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o700); err != nil {
		return err
	}

	// Root in a rootless podman is you; docker gets your own user, which owns the folder.
	user := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	if filepath.Base(engine) == "podman" || os.Getuid() < 0 {
		user = "0:0"
	}

	_ = exec.CommandContext(ctx, engine, "rm", "-f", name).Run()

	// podman on macOS starts the container even when it can't publish the port, and then
	// another program answers there: say which, rather than wait for zot.
	if err := portFree(ctx, port); err != nil {
		return err
	}

	s := ui.Begin("Starting zot (%s, container %s)", engine, name)

	run := []string{
		"run", "-d", "--name", name, "--restart", "unless-stopped",
		"-p", port + ":" + port,
		"-v", dir + ":" + zot.ConfigDir + ":ro",
		"-v", filepath.Join(dir, "data") + ":" + zot.StorageDir,
		"--user", user, "--read-only", "--tmpfs", "/tmp",
		zot.Image, "serve", zot.ConfigDir + "/" + zot.ConfigFile,
	}

	if out, err := exec.CommandContext(ctx, engine, run...).CombinedOutput(); err != nil {
		s.Fail("zot didn't start")

		return fmt.Errorf("%s couldn't start zot (%w)\n%s", engine, err, strings.TrimSpace(string(out)))
	}

	machinePw, err := w.ReadSecret(filepath.Join(workspace.ZotDir, "machine-password"))
	if err != nil {
		return err
	}

	local := net.JoinHostPort("127.0.0.1", port)

	deadline := time.Now().Add(90 * time.Second)

	for {
		status, err := AskZot(ctx, w, local, "/v2/", zot.MachineUser, machinePw, nil)
		if err == nil && status == http.StatusOK {
			break
		}

		if time.Now().After(deadline) {
			s.Fail("zot doesn't answer")

			logs, _ := exec.CommandContext(ctx, engine, "logs", "--tail", "20", name).CombinedOutput()

			return fmt.Errorf("zot at %s: %v (status %d)\n%s", local, err, status, strings.TrimSpace(string(logs)))
		}

		if err := rollout.Sleep(ctx, time.Second); err != nil {
			return err
		}
	}

	s.Succeed("zot is running at %s, and the machines reach it at %s", local, w.Context.Spec.Zot.Address)
	ui.Hint("It keeps running until you stop it with %s, even if you restart this machine", ui.Code("thyra zot down"))

	return nil
}

// portFree checks that no other program listens on port here, after a moment for a
// container just removed to let go of it.
func portFree(ctx context.Context, port string) error {
	var err error

	for range 10 {
		var l net.Listener
		if l, err = net.Listen("tcp", ":"+port); err == nil {
			return l.Close()
		}

		if err := rollout.Sleep(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}

	stop := "Find out which one with lsof -i :" + port + ", and stop it"
	if runtime.GOOS == "darwin" && (port == "5000" || port == "7000") {
		stop = "On macOS that's the AirPlay Receiver, which you can turn off in System Settings > General > AirDrop & Handoff"
	}

	return fmt.Errorf("another program on this machine uses port %s, so zot can't start (%w). %s. You can also give zot another port with "+
		"thyra zot config --address <host>:<port>. If the installer is in zot, change the port in spec.os.installer as well", port, err, stop)
}

// AskZot asks zot at address for path with a login, trusting the workspace's CA, and
// decodes JSON into out when given.
func AskZot(ctx context.Context, w *workspace.Workspace, address, path, user, pw string, out any) (int, error) {
	c := &http.Client{Timeout: 5 * time.Second, Transport: ZotTransport(w)}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+address+path, nil)
	if err != nil {
		return 0, err
	}

	req.SetBasicAuth(user, pw)

	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, err
		}
	}

	return resp.StatusCode, nil
}
