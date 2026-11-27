package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStdioServesToolsList(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "opensearch-mcp")
	if out, err := exec.Command("/snap/go/current/bin/go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		if out2, err2 := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err2 != nil {
			t.Fatalf("build: %v\n%s\n%s", err, out, out2)
		}
	}
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	envs := write("envs.yaml", `defaults: {repo: example-backend, version_json_path: "$.version_number", namespace_field: kubernetes.namespace.keyword, time_field: "@timestamp"}
repos: {example-backend: {}}
envs:
  beta: {index: "example-eks-staging-*", namespace: example-beta}
`, 0o600)
	cfg := write("config.yaml", fmt.Sprintf("opensearch: {url: \"https://os.example:9200\", username: u, password_env: OS_STDIO_TEST_PW}\nenvs_file: %s\n", envs), 0o600)
	sec := write("secrets.env", "OS_STDIO_TEST_PW=not-a-real-password\n", 0o600)

	cmd := exec.Command(bin, "--stdio", "--config", cfg, "--secrets", sec)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	fmt.Fprintln(in, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	fmt.Fprintln(in, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	fmt.Fprintln(in, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)

	got := make(chan []string, 1)
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var m struct {
				ID     int `json:"id"`
				Result struct {
					Tools []struct{ Name string } `json:"tools"`
				} `json:"result"`
			}
			if json.Unmarshal(sc.Bytes(), &m) != nil || m.ID != 2 {
				continue
			}
			var names []string
			for _, tl := range m.Result.Tools {
				names = append(names, tl.Name)
			}
			got <- names
			return
		}
		got <- nil
	}()
	select {
	case names := <-got:
		joined := strings.Join(names, ",")
		for _, want := range []string{"search", "count", "histogram", "fields"} {
			if !strings.Contains(","+joined+",", ","+want+",") {
				t.Errorf("tools = %v, missing %s; stderr: %s", names, want, stderr.String())
			}
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("timeout; stderr: %s", stderr.String())
	}
}
