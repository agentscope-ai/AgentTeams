// Command envproxy runs in a dedicated Linux network namespace. A client
// joins just that namespace, never this process or its filesystem.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/pkg/envproxy"
)

const port = "18443"

func main() {
	if err := run(); err != nil {
		// Do not include configuration, request data or command output.
		fmt.Fprintln(os.Stderr, "envproxy startup or readiness failure")
		os.Exit(1)
	}
}

func run() error {
	switch {
	case len(os.Args) == 2 && os.Args[1] == "project":
		var values map[string]string
		if err := json.NewDecoder(os.Stdin).Decode(&values); err != nil {
			return err
		}
		env, c, err := envproxy.Project(values)
		if err != nil {
			return err
		}
		data, err := json.Marshal(c)
		if err != nil {
			return err
		}
		f, err := os.OpenFile("envproxy.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
		if err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		if err := os.WriteFile("envproxy.crt", c.Certificate, 0644); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(env)
	case len(os.Args) == 2 && os.Args[1] == "check-approval-v1":
		conn, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second)
		if err != nil {
			return err
		}
		return conn.Close()
	case len(os.Args) == 2 && os.Args[1] == "init":
		return configure(true)
	case len(os.Args) == 2 && os.Args[1] == "net-init":
		return configure(false)
	case len(os.Args) != 2 || (os.Args[1] != "serve" && os.Args[1] != "serve-project" && os.Args[1] != "serve-mounted"):
		return errors.New("expected project, init, serve, serve-project or check-approval-v1")
	}
	data, err := os.ReadFile("/envproxy.json")
	if err != nil {
		return err
	}
	var c envproxy.Config
	if err := json.Unmarshal(data, &c); err != nil {
		return err
	}
	if os.Args[1] == "serve-mounted" {
		if err := c.LoadMounted("/var/run/agentteams-private"); err != nil {
			return err
		}
	} else if (os.Args[1] == "serve-project") != c.ProjectListener {
		return errors.New("inconsistent proxy mode")
	}
	if c.ProjectListener {
		project, err := c.ProjectServer()
		if err != nil {
			return err
		}
		project.Addr = "127.0.0.1:" + port
		return project.ListenAndServeTLS("", "")
	}
	server, err := c.Server()
	if err != nil {
		return err
	}
	done := make(chan error, 2)
	for _, addr := range listeners() {
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		go func() { done <- server.ServeTLS(listener, "", "") }()
	}
	return <-done
}

func listeners() map[string]string {
	result := map[string]string{"iptables": "127.0.0.1:" + port}
	if b, err := os.ReadFile("/proc/net/if_inet6"); err == nil && len(b) > 0 {
		result["ip6tables"] = "[::1]:" + port
	}
	return result
}

// Only init runs with NET_ADMIN. The proxy UID is exempt from redirection
// so its own verified upstream connection cannot loop.
func configure(serve bool) error {
	for tool := range listeners() {
		rule := []string{"-w", "5", "-t", "nat", "-C", "OUTPUT", "-p", "tcp", "--dport", "443",
			"-m", "owner", "!", "--uid-owner", "65532", "-j", "REDIRECT", "--to-ports", port}
		if exec.Command(tool, rule...).Run() != nil {
			rule[4] = "-A"
			if err := exec.Command(tool, rule...).Run(); err != nil {
				return err
			}
		}
	}
	if !serve {
		return nil
	}
	setpriv, err := exec.LookPath("setpriv")
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	return syscall.Exec(setpriv, []string{setpriv, "--reuid=65532", "--regid=65532", "--clear-groups",
		"--bounding-set=-all", "--no-new-privs", self, "serve"}, os.Environ())
}
