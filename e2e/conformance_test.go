package e2e_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// sutStartTimeout bounds how long an already-built SUT may take to bind its
// port and announce it. Compilation happens in a separate, unbounded step
// before this clock starts, so it only has to cover process startup.
const sutStartTimeout = 30 * time.Second

// syncBuffer is an io.Writer safe for concurrent use. exec.Cmd writes to a
// non-*os.File Stderr from a copier goroutine, so a plain bytes.Buffer would
// race with the test goroutine reading it to build a failure message.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForServer(url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for server at %s", url)
}

func runSUT(t *testing.T, sutDir string, mode string) (*exec.Cmd, string, *syncBuffer) {
	t.Helper()

	// Build the TCK SUT into a temporary binary instead of launching via
	// `go run`. Killing `go run` only terminates the parent wrapper and leaves
	// its compiled grandchild holding port 9999/9998 across local reruns.
	sutBin := filepath.Join(t.TempDir(), "tck-sut")
	buildCmd := exec.Command("go", "build", "-o", sutBin, "sut.go", "sut_agent_executor.go")
	buildCmd.Dir = sutDir
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build TCK SUT in %s: %v\nOutput:\n%s", sutDir, err, out)
	}

	sutCmd := exec.Command(sutBin, "-mode", mode)
	sutCmd.Dir = sutDir
	var sutOut syncBuffer
	sutCmd.Stdout = &sutOut
	sutCmd.Stderr = &sutOut
	if err := sutCmd.Start(); err != nil {
		t.Fatalf("failed to start SUT (%s): %v", mode, err)
	}
	t.Cleanup(func() {
		_ = sutCmd.Process.Kill()
		_ = sutCmd.Wait()
	})

	sutURL := "http://127.0.0.1:9999"
	if err := waitForServer(sutURL+"/agent", sutStartTimeout); err != nil {
		_ = sutCmd.Process.Kill()
		_ = sutCmd.Wait()
		t.Fatalf("Server (%s) failed to start. Logs:\n%s", mode, sutOut.String())
	}
	return sutCmd, sutURL, &sutOut
}

type runnerFunc func(args ...string) *exec.Cmd

// unwrapSendTask extracts the Task from a `send -o json` result. The CLI emits
// it as the A2A protocol's App-B SendMessageResponse wrapper — {"task":{…}} for
// a Task (SPEC §11.3 L421 / Appendix B L567) — so the task's fields (including
// "status") live one level down under the top-level "task" key, not at the root.
// It fails the test cleanly (t.Fatalf) when the wrapper or its task object is
// absent, instead of panicking on an unchecked type assertion.
func unwrapSendTask(t *testing.T, out []byte) map[string]any {
	t.Helper()
	var resp map[string]any
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("failed to parse send JSON: %v\nOutput: %s", err, out)
	}
	task, ok := resp["task"].(map[string]any)
	if !ok {
		t.Fatalf("send output missing App-B \"task\" wrapper object: %s", out)
	}
	return task
}

func TestConformance(t *testing.T) {
	cmdBuild := exec.Command("go", "build", "-o", "../bin/a2acli", "../cmd/a2acli")
	if out, err := cmdBuild.CombinedOutput(); err != nil {
		t.Fatalf("failed to build a2acli: %v\nOutput:\n%s", err, string(out))
	}

	a2aGoSrc := os.Getenv("A2A_GO_SRC")
	if a2aGoSrc == "" {
		a2aGoSrc = "../../github/a2a-go"
	}
	sutDir := a2aGoSrc + "/e2e/tck"

	simpleSrc := os.Getenv("A2A_SIMPLE_SRC")
	if simpleSrc == "" {
		simpleSrc = "../../a2a-simple"
	}
	if _, err := os.Stat(simpleSrc); os.IsNotExist(err) {
		if _, err := os.Stat("/workspace/a2a-experiments"); err == nil {
			simpleSrc = "/workspace/a2a-experiments"
		} else {
			home, _ := os.UserHomeDir()
			simpleSrc = filepath.Join(home, "projects/a2a-simple")
		}
	}
	if abs, err := filepath.Abs(simpleSrc); err == nil {
		simpleSrc = abs
	}

	cliPath := "../bin/a2acli"
	cacheDir := t.TempDir()

	runCLI := func(args ...string) *exec.Cmd {
		cmd := exec.Command(cliPath, args...)
		cmd.Env = append(os.Environ(),
			"GOLANG_PROTOBUF_REGISTRATION_CONFLICT=ignore",
			"XDG_CACHE_HOME="+cacheDir,
		)
		return cmd
	}

	t.Run("JSON-RPC", func(t *testing.T) { testJSONRPCSuite(t, sutDir, runCLI) })
	t.Run("gRPC", func(t *testing.T) { testGRPCSuite(t, sutDir, runCLI) })
	t.Run("A2A-0.3.0", func(t *testing.T) { test030Suite(t, runCLI) })
	t.Run("A2UI-Extension-v1.0", func(t *testing.T) { testA2UISuite(t, simpleSrc, runCLI) })
	t.Run("A2A-Simple-MultiTransport", func(t *testing.T) { testMultiTransportSuite(t, simpleSrc, runCLI) })
	t.Run("A2A-Simple-Multimodal", func(t *testing.T) { testMultimodalSuite(t, simpleSrc, runCLI) })
	t.Run("JourneySuites", func(t *testing.T) { testJourneySuites(t, simpleSrc, runCLI) })
}

func testJSONRPCSuite(t *testing.T, sutDir string, runCLI runnerFunc) {
	if _, err := os.Stat(sutDir); os.IsNotExist(err) {
		t.Skipf("a2a-go SDK source not found at %s", sutDir)
	}
	_, sutURL, _ := runSUT(t, sutDir, "http")

	t.Run("Describe", func(t *testing.T) {
		cmd := runCLI("discover", "--output", "json", "-u", sutURL)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("discover failed: %v\nOutput: %s", err, out)
		}
		var card map[string]any
		if err := json.Unmarshal(out, &card); err != nil {
			t.Fatalf("failed to parse JSON: %v", err)
		}
		if name, _ := card["name"].(string); name != "TCK Core Agent" {
			t.Errorf("expected TCK Core Agent, got %v", name)
		}
	})

	t.Run("SendWait", func(t *testing.T) {
		cmd := runCLI("send", "hello", "--no-tui", "--wait", "-u", sutURL)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("send --wait failed: %v\nOutput: %s", err, out)
		}
		task := unwrapSendTask(t, out)
		status, ok := task["status"].(map[string]any)
		if !ok {
			t.Fatalf("send --wait output missing status object: %s", out)
		}
		if status["state"] != "TASK_STATE_COMPLETED" {
			t.Errorf("expected TASK_STATE_COMPLETED, got %v", status["state"])
		}
	})

	t.Run("SendStdin", func(t *testing.T) {
		cmd := runCLI("send", "--output", "json", "--wait", "-u", sutURL)
		cmd.Stdin = bytes.NewBufferString("hello from stdin")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("send via stdin failed: %v\nOutput: %s", err, out)
		}
		task := unwrapSendTask(t, out)
		status, ok := task["status"].(map[string]any)
		if !ok {
			t.Fatalf("send via stdin output missing status object: %s", out)
		}
		if status["state"] != "TASK_STATE_COMPLETED" {
			t.Errorf("expected TASK_STATE_COMPLETED, got %v", status["state"])
		}
	})

	t.Run("ConformanceSmoke", func(t *testing.T) {
		cmd := runCLI("conformance", "--output", "json", "-u", sutURL)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("conformance command failed: %v\nOutput: %s", err, out)
		}
		var result struct {
			Passed  bool `json:"passed"`
			Results []struct {
				Name    string `json:"name"`
				Passed  bool   `json:"passed"`
				Skipped bool   `json:"skipped"`
				Message string `json:"message"`
			} `json:"results"`
		}
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatalf("failed to parse conformance JSON: %v\nOutput: %s", err, out)
		}
		if !result.Passed {
			for _, r := range result.Results {
				if !r.Passed && !r.Skipped {
					t.Errorf("conformance check %q failed: %s", r.Name, r.Message)
				}
			}
		}
	})
}

func testGRPCSuite(t *testing.T, sutDir string, runCLI runnerFunc) {
	if _, err := os.Stat(sutDir); os.IsNotExist(err) {
		t.Skipf("a2a-go SDK source not found at %s", sutDir)
	}
	_, sutURL, _ := runSUT(t, sutDir, "grpc")

	t.Run("SendWait", func(t *testing.T) {
		cmd := runCLI("send", "hello", "--no-tui", "--wait", "-u", sutURL)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("send --wait (gRPC) failed: %v\nOutput: %s", err, out)
		}
		task := unwrapSendTask(t, out)
		status, ok := task["status"].(map[string]any)
		if !ok {
			t.Fatalf("send --wait (gRPC) output missing status object: %s", out)
		}
		if status["state"] != "TASK_STATE_COMPLETED" {
			t.Errorf("expected TASK_STATE_COMPLETED, got %v", status["state"])
		}
	})

	t.Run("ForcegRPC", func(t *testing.T) {
		cmd := runCLI("send", "hello", "--no-tui", "--wait", "-u", sutURL, "--transport", "grpc")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("send --wait --transport grpc failed: %v\nOutput: %s", err, out)
		}
	})
}

// test030Suite exercises the --protocol 0.3.0 compat transport against the
// vendored 0.3 SUT. The fixture is a nested module inside this repo (see
// fixtures/v0_3_sut/README.md); it used to be resolved from $A2A_GO_SRC, but
// upstream deleted that path, which silently skipped this suite for months.
// Its absence is therefore fatal, not a skip — it ships with the checkout.
func test030Suite(t *testing.T, runCLI runnerFunc) {
	const compatSutDir = "fixtures/v0_3_sut"
	if _, err := os.Stat(compatSutDir); err != nil {
		t.Fatalf("vendored 0.3.0 compat SUT not found at %s: %v", compatSutDir, err)
	}

	// Build the SUT before running it, rather than launching it under `go run`.
	// The handshake below reads the SUT's ephemeral port off stdout, and that
	// channel has to carry nothing but the port: `go run` emits "go: downloading
	// …" progress on a cold module cache, which would otherwise be read as the
	// port and fail the suite deterministically on any fresh clone. Building
	// separately also keeps the full compiler output available as a diagnostic,
	// and means the server below is our direct child, so killing it works —
	// `go run` execs the binary as a grandchild and would leak it holding a port.
	sutBin := filepath.Join(t.TempDir(), "v0_3_sut")
	buildCmd := exec.Command("go", "build", "-o", sutBin, ".")
	buildCmd.Dir = compatSutDir
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build the 0.3.0 SUT in %s: %v\nOutput:\n%s", compatSutDir, err, out)
	}

	sutCmd := exec.Command(sutBin, "server")
	sutCmd.Dir = compatSutDir
	stdout, err := sutCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("failed to pipe 0.3.0 SUT stdout: %v", err)
	}
	// Keep stderr separate from the port channel, but captured, so it can be
	// quoted in every failure below.
	var sutErr syncBuffer
	sutCmd.Stderr = &sutErr
	if err := sutCmd.Start(); err != nil {
		t.Fatalf("failed to start 0.3.0 SUT: %v", err)
	}
	defer func() {
		_ = sutCmd.Process.Kill()
		_ = sutCmd.Wait()
	}()

	// The SUT announces its port as the first line of stdout. Wait for it rather
	// than sleeping a fixed interval.
	type sutLine struct {
		text string
		err  error
	}
	lineCh := make(chan sutLine, 1)
	go func() {
		text, err := bufio.NewReader(stdout).ReadString('\n')
		lineCh <- sutLine{text: text, err: err}
	}()

	var portStr string
	select {
	case line := <-lineCh:
		if line.text == "" {
			t.Fatalf("0.3.0 SUT exited without announcing a port: %v\nStderr:\n%s", line.err, sutErr.String())
		}
		portStr = line.text
	case <-time.After(sutStartTimeout):
		t.Fatalf("timed out after %s waiting for the 0.3.0 SUT to announce its port.\nStderr:\n%s",
			sutStartTimeout, sutErr.String())
	}

	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		t.Fatalf("failed to parse 0.3.0 SUT port from %q: %v\nStderr:\n%s", portStr, err, sutErr.String())
	}
	if port == 0 {
		t.Fatalf("failed to capture 0.3.0 SUT port. Stdout:\n%s\nStderr:\n%s", portStr, sutErr.String())
	}

	sutURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	t.Run("Describe", func(t *testing.T) {
		cmd := runCLI("discover", "--output", "json", "-u", sutURL, "--protocol", "0.3.0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("discover 0.3.0 failed: %v\nOutput: %s", err, out)
		}
		var card map[string]any
		if err := json.Unmarshal(out, &card); err != nil {
			t.Fatalf("failed to parse JSON: %v", err)
		}
		if name, _ := card["name"].(string); name != "Compat Test Agent" {
			t.Errorf("expected Compat Test Agent, got %v", name)
		}
	})

	t.Run("SendWait", func(t *testing.T) {
		cmd := runCLI("send", "ping", "--no-tui", "--wait", "-u", sutURL, "--protocol", "0.3.0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("send --wait 0.3.0 failed: %v\nOutput: %s", err, out)
		}
		// send -o json emits the App-B SendMessageResponse wrapper — a Message
		// response arrives as {"message":{…}} (SPEC §11.3 L421 / Appendix B
		// L567), so "messageId" lives under the "message" key, not at the root.
		var resp map[string]any
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("failed to parse send JSON: %v\nOutput: %s", err, out)
		}
		message, ok := resp["message"].(map[string]any)
		if !ok {
			t.Fatalf("send output missing App-B \"message\" wrapper object: %s", out)
		}
		if _, ok := message["messageId"]; !ok {
			t.Fatalf("expected Message response with messageId, got: %v", message)
		}
	})
}

func testA2UISuite(t *testing.T, simpleSrc string, runCLI runnerFunc) {
	if os.Getenv("GOOGLE_CLOUD_PROJECT") == "" || os.Getenv("GOOGLE_CLOUD_LOCATION") == "" {
		t.Skip("skipping A2UI extension e2e test: GOOGLE_CLOUD_PROJECT and GOOGLE_CLOUD_LOCATION environment variables must be set")
	}
	if _, err := os.Stat(simpleSrc); os.IsNotExist(err) {
		t.Skipf("a2a-simple source not found at %s", simpleSrc)
	}
	if os.Getenv("GOOGLE_CLOUD_PROJECT") == "" {
		t.Skipf("GOOGLE_CLOUD_PROJECT not set — skipping A2UI test (requires Vertex AI credentials)")
	}

	a2uiBin := filepath.Join(t.TempDir(), "a2ui")
	buildA2UI := exec.Command("go", "build", "-o", a2uiBin, "./cmd/a2ui")
	buildA2UI.Dir = simpleSrc
	if out, err := buildA2UI.CombinedOutput(); err != nil {
		t.Fatalf("failed to build a2a-simple a2ui: %v\nOutput: %s", err, out)
	}

	const httpPort = 9016
	sutCmd := exec.Command(a2uiBin, "-port", fmt.Sprintf("%d", httpPort))
	sutCmd.Dir = simpleSrc
	var sutOut bytes.Buffer
	sutCmd.Stdout = &sutOut
	sutCmd.Stderr = &sutOut
	if err := sutCmd.Start(); err != nil {
		t.Fatalf("failed to start a2ui server: %v", err)
	}
	defer func() { _ = sutCmd.Process.Kill() }()

	sutURL := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	if err := waitForServer(sutURL+"/.well-known/agent-card.json", 20*time.Second); err != nil {
		t.Fatalf("a2ui server failed to start. Logs:\n%s", sutOut.String())
	}

	t.Run("Validate", func(t *testing.T) {
		cmd := runCLI("a2ui", "validate", "--output", "json", "-u", sutURL, "--probe", "show me a showcase card about cats")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("a2ui validate failed unexpectedly: %v\nOutput: %s", err, out)
		}

		var report struct {
			Passed  bool `json:"passed"`
			Results []struct {
				Name    string `json:"name"`
				Passed  bool   `json:"passed"`
				Skipped bool   `json:"skipped"`
				Message string `json:"message"`
			} `json:"results"`
		}
		if err := json.Unmarshal(out, &report); err != nil {
			t.Fatalf("failed to parse validation JSON: %v\nOutput: %s", err, out)
		}

		if !report.Passed {
			for _, r := range report.Results {
				if !r.Passed && !r.Skipped {
					t.Errorf("unexpected FAIL: %s — %s", r.Name, r.Message)
				}
			}
		}
	})
}

func testMultiTransportSuite(t *testing.T, simpleSrc string, runCLI runnerFunc) {
	if _, err := os.Stat(simpleSrc); os.IsNotExist(err) {
		t.Skipf("a2a-simple source not found at %s", simpleSrc)
	}

	echoBin := filepath.Join(t.TempDir(), "grpc-echo")
	buildEcho := exec.Command("go", "build", "-o", echoBin, "./cmd/grpc-echo")
	buildEcho.Dir = simpleSrc
	if out, err := buildEcho.CombinedOutput(); err != nil {
		t.Fatalf("failed to build a2a-simple grpc-echo: %v\nOutput: %s", err, out)
	}

	const httpPort, grpcPort = 9014, 9015
	sutCmd := exec.Command(echoBin,
		"-port", fmt.Sprintf("%d", httpPort),
		"-grpc-port", fmt.Sprintf("%d", grpcPort))
	sutCmd.Dir = simpleSrc
	var sutOut bytes.Buffer
	sutCmd.Stdout = &sutOut
	sutCmd.Stderr = &sutOut
	if err := sutCmd.Start(); err != nil {
		t.Fatalf("failed to start a2a-simple grpc-echo: %v", err)
	}
	defer func() { _ = sutCmd.Process.Kill() }()

	sutURL := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	if err := waitForServer(sutURL+"/.well-known/agent-card.json", 20*time.Second); err != nil {
		t.Fatalf("grpc-echo failed to start. Logs:\n%s", sutOut.String())
	}

	t.Run("Discover", func(t *testing.T) {
		cmd := runCLI("discover", "--output", "json", "-u", sutURL)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("discover failed: %v\nOutput: %s", err, out)
		}
		var card struct {
			SupportedInterfaces []struct {
				ProtocolBinding string `json:"protocolBinding"`
			} `json:"supportedInterfaces"`
		}
		if err := json.Unmarshal(out, &card); err != nil {
			t.Fatalf("failed to parse card JSON: %v\nOutput: %s", err, out)
		}
		got := map[string]bool{}
		for _, i := range card.SupportedInterfaces {
			got[i.ProtocolBinding] = true
		}
		for _, want := range []string{"JSONRPC", "HTTP+JSON", "GRPC"} {
			if !got[want] {
				t.Errorf("expected card to advertise %s transport; got %v", want, got)
			}
		}
	})

	assertEchoCompleted := func(t *testing.T, transport string) {
		t.Helper()
		args := []string{"send", "hello-" + transport, "--output", "json", "--wait", "-u", sutURL}
		if transport != "" {
			args = append(args, "--transport", transport)
		}
		cmd := runCLI(args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("send (%s) failed: %v\nOutput: %s", transport, err, out)
		}
		// send -o json emits the App-B SendMessageResponse wrapper {"task":{…}}
		// (SPEC §11.3 / Appendix B), so the Task fields live under "task".
		var resp struct {
			Task struct {
				Status struct {
					State string `json:"state"`
				} `json:"status"`
				Artifacts []struct {
					Name string `json:"name"`
				} `json:"artifacts"`
			} `json:"task"`
		}
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("failed to parse task JSON (%s): %v\nOutput: %s", transport, err, out)
		}
		task := resp.Task
		if task.Status.State != "TASK_STATE_COMPLETED" {
			t.Errorf("[%s] expected TASK_STATE_COMPLETED, got %q", transport, task.Status.State)
		}
		found := false
		for _, a := range task.Artifacts {
			if a.Name == "part-0-text" {
				found = true
			}
		}
		if !found {
			t.Errorf("[%s] expected artifact 'part-0-text', got %+v", transport, task.Artifacts)
		}
	}

	t.Run("JSONRPC", func(t *testing.T) { assertEchoCompleted(t, "jsonrpc") })
	t.Run("REST", func(t *testing.T) { assertEchoCompleted(t, "rest") })
	t.Run("gRPC", func(t *testing.T) { assertEchoCompleted(t, "grpc") })
}

func testMultimodalSuite(t *testing.T, simpleSrc string, runCLI runnerFunc) {
	if _, err := os.Stat(simpleSrc); os.IsNotExist(err) {
		t.Skipf("a2a-simple source not found at %s", simpleSrc)
	}

	// The multimodal fixture's "all-artifacts" skill fails fast unless all five
	// deterministic media assets exist. They are deliberately gitignored in
	// a2a-experiments and are produced by scripts/gen-assets.sh (needs ffmpeg),
	// so a fresh clone never has them. Preflight here: without this, the suite
	// runs anyway and reports "missing expected artifact type", which looks like
	// a product defect rather than an unmet local prerequisite.
	//
	// Locally this is a skip. In CI it is a hard failure: the workflow runs
	// gen-assets.sh before the suite, and that script cannot fail soft (it is
	// set -euo pipefail and exits 1 without ffmpeg, failing the step). But the
	// workflow checks out a2a-experiments at a floating ref, so fixture drift
	// can rename or relocate an asset while the script still exits 0. Skipping
	// on that would mean a green build with this suite silently not running.
	assetsPath := filepath.Join(simpleSrc, "cmd/multimodal/testdata/assets")
	for _, asset := range []string{"sample.png", "sample.wav", "sample.mp3", "sample.mp4", "sample.pdf"} {
		if _, err := os.Stat(filepath.Join(assetsPath, asset)); err != nil {
			msg := fmt.Sprintf("multimodal test assets not generated (%s missing in %s); "+
				"run ./scripts/gen-assets.sh in %s to generate them", asset, assetsPath, simpleSrc)
			// CI=true is set automatically by GitHub Actions.
			if os.Getenv("CI") != "" {
				t.Fatalf("%s — CI generates these assets before the suite, "+
					"so this must fail rather than skip", msg)
			}
			t.Skipf("%s", msg)
		}
	}

	multiBin := filepath.Join(t.TempDir(), "multimodal")
	buildMulti := exec.Command("go", "build", "-o", multiBin, "./cmd/multimodal")
	buildMulti.Dir = simpleSrc
	if out, err := buildMulti.CombinedOutput(); err != nil {
		t.Fatalf("failed to build a2a-simple multimodal: %v\nOutput: %s", err, out)
	}

	const httpPort = 9018
	sutCmd := exec.Command(multiBin,
		"-port", fmt.Sprintf("%d", httpPort),
		"-assets", assetsPath)
	sutCmd.Dir = simpleSrc
	var sutOut bytes.Buffer
	sutCmd.Stdout = &sutOut
	sutCmd.Stderr = &sutOut
	if err := sutCmd.Start(); err != nil {
		t.Fatalf("failed to start multimodal server: %v", err)
	}
	defer func() { _ = sutCmd.Process.Kill() }()

	sutURL := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	if err := waitForServer(sutURL+"/.well-known/agent-card.json", 20*time.Second); err != nil {
		t.Fatalf("multimodal server failed to start. Logs:\n%s", sutOut.String())
	}

	t.Run("ArtifactTypes", func(t *testing.T) {
		cmd := runCLI("send", "all-artifacts", "--wait", "--output", "json", "-u", sutURL)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("send all-artifacts failed: %v\nOutput: %s", err, out)
		}

		// send -o json emits the App-B SendMessageResponse wrapper {"task":{…}}
		// (SPEC §11.3 / Appendix B), so the Task fields live under "task".
		var resp struct {
			Task struct {
				Status struct {
					State string `json:"state"`
					// The fixture explains a non-COMPLETED state in
					// status.message; surface it so a failure is
					// self-diagnosing instead of reporting a bare state.
					Message struct {
						Parts []struct {
							Text string `json:"text,omitempty"`
						} `json:"parts"`
					} `json:"message"`
				} `json:"status"`
				Artifacts []struct {
					Name        string `json:"name"`
					Description string `json:"description"`
					Parts       []struct {
						Text      string `json:"text,omitempty"`
						Data      any    `json:"data,omitempty"`
						Raw       string `json:"raw,omitempty"`
						URL       string `json:"url,omitempty"`
						MediaType string `json:"mediaType"`
					} `json:"parts"`
				} `json:"artifacts"`
			} `json:"task"`
		}
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("failed to parse task JSON: %v\nOutput: %s", err, out)
		}
		task := resp.Task

		if task.Status.State != "TASK_STATE_COMPLETED" {
			var agentMsg strings.Builder
			for _, p := range task.Status.Message.Parts {
				agentMsg.WriteString(p.Text)
			}
			t.Errorf("expected TASK_STATE_COMPLETED, got %q (agent message: %s)",
				task.Status.State, agentMsg.String())
		}

		gotTypes := map[string]bool{}
		for _, art := range task.Artifacts {
			if len(art.Parts) == 0 {
				t.Errorf("artifact %q has no parts", art.Name)
				continue
			}
			p := art.Parts[0]
			switch art.Name {
			case "text-artifact":
				gotTypes["text"] = true
				if p.Text == "" {
					t.Errorf("expected populated text in text-artifact, got %q", p.Text)
				}
			case "data-artifact":
				gotTypes["data"] = true
				if p.Data == nil {
					t.Errorf("expected populated data in data-artifact")
				}
			case "raw-artifact":
				gotTypes["raw"] = true
				if p.Raw == "" {
					t.Errorf("expected base64 raw binary in raw-artifact, got %q", p.Raw)
				}
				if p.MediaType != "image/png" {
					t.Errorf("expected mediaType image/png, got %q", p.MediaType)
				}
			case "fileurl-artifact":
				gotTypes["url"] = true
				if p.URL == "" {
					t.Errorf("expected URL in fileurl-artifact, got %q", p.URL)
				}
				if p.MediaType != "audio/mp3" {
					t.Errorf("expected mediaType audio/mp3, got %q", p.MediaType)
				}
			}
		}

		for _, want := range []string{"text", "data", "raw", "url"} {
			if !gotTypes[want] {
				t.Errorf("missing expected artifact type: %s", want)
			}
		}
	})

	t.Run("TaskStates", func(t *testing.T) {
		statesToTest := []struct {
			input string
			want  string
		}{
			{"state-completed", "TASK_STATE_COMPLETED"},
			{"state-failed", "TASK_STATE_FAILED"},
			{"state-input-required", "TASK_STATE_INPUT_REQUIRED"},
			{"state-auth-required", "TASK_STATE_AUTH_REQUIRED"},
		}

		for _, tc := range statesToTest {
			t.Run(tc.input, func(t *testing.T) {
				cmd := runCLI("send", tc.input, "--wait", "--output", "json", "-u", sutURL)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("send %q failed: %v\nOutput: %s", tc.input, err, out)
				}

				// send -o json emits the App-B SendMessageResponse wrapper
				// {"task":{…}} (SPEC §11.3 / Appendix B).
				var resp struct {
					Task struct {
						Status struct {
							State string `json:"state"`
						} `json:"status"`
					} `json:"task"`
				}
				if err := json.Unmarshal(out, &resp); err != nil {
					t.Fatalf("failed to parse task JSON: %v\nOutput: %s", err, out)
				}
				task := resp.Task

				if task.Status.State != tc.want {
					t.Errorf("expected task state %q, got %q", tc.want, task.Status.State)
				}
			})
		}
	})
}

func testJourneySuites(t *testing.T, simpleSrc string, runCLI runnerFunc) {
	if _, err := os.Stat(simpleSrc); os.IsNotExist(err) {
		t.Skipf("a2a-simple source not found at %s", simpleSrc)
	}

	echoBin := filepath.Join(t.TempDir(), "grpc-echo")
	buildEcho := exec.Command("go", "build", "-o", echoBin, "./cmd/grpc-echo")
	buildEcho.Dir = simpleSrc
	if out, err := buildEcho.CombinedOutput(); err != nil {
		t.Fatalf("failed to build a2a-simple grpc-echo: %v\nOutput: %s", err, out)
	}

	const httpPort = 9022
	sutCmd := exec.Command(echoBin,
		"-port", fmt.Sprintf("%d", httpPort),
		"-grpc-port", fmt.Sprintf("%d", httpPort+1))
	sutCmd.Dir = simpleSrc
	var sutOut bytes.Buffer
	sutCmd.Stdout = &sutOut
	sutCmd.Stderr = &sutOut
	if err := sutCmd.Start(); err != nil {
		t.Fatalf("failed to start grpc-echo server: %v", err)
	}
	defer func() { _ = sutCmd.Process.Kill() }()

	sutURL := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	if err := waitForServer(sutURL+"/.well-known/agent-card.json", 20*time.Second); err != nil {
		t.Fatalf("grpc-echo server failed to start. Logs:\n%s", sutOut.String())
	}

	t.Run("PositionalURLDiscover", func(t *testing.T) {
		cmd := runCLI("discover", sutURL)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("discover positional URL failed: %v\nOutput: %s", err, out)
		}
		if !strings.Contains(string(out), "Multi-Transport Echo Server") {
			t.Errorf("expected agent name in discover output, got:\n%s", string(out))
		}
	})

	t.Run("ZeroArgValidation", func(t *testing.T) {
		cmd := runCLI("version", "invalid_arg")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Errorf("expected error for version with positional arg, got success:\n%s", string(out))
		}
	})

	t.Run("ContextContinuity", func(t *testing.T) {
		cmd1 := runCLI("send", "Turn 1 message", "-u", sutURL, "--wait")
		out1, err := cmd1.CombinedOutput()
		if err != nil {
			t.Fatalf("turn 1 failed: %v\nOutput: %s", err, out1)
		}

		ctxLine := ""
		for _, line := range strings.Split(string(out1), "\n") {
			if strings.HasPrefix(line, "Context ID:") {
				ctxLine = strings.TrimSpace(strings.TrimPrefix(line, "Context ID:"))
				break
			}
		}
		if ctxLine == "" {
			t.Fatalf("expected Context ID in turn 1 output, got:\n%s", string(out1))
		}

		cmd2 := runCLI("send", "Turn 2 message", "-u", sutURL, "--context", ctxLine, "--wait")
		out2, err := cmd2.CombinedOutput()
		if err != nil {
			t.Fatalf("turn 2 failed: %v\nOutput: %s", err, out2)
		}
		if !strings.Contains(string(out2), ctxLine) {
			t.Errorf("expected Turn 2 output to contain context ID %s, got:\n%s", ctxLine, string(out2))
		}
	})

	t.Run("TerminalTaskStrict", func(t *testing.T) {
		cmd1 := runCLI("send", "Task to complete", "-u", sutURL, "--wait")
		out1, err := cmd1.CombinedOutput()
		if err != nil {
			t.Fatalf("task creation failed: %v\nOutput: %s", err, out1)
		}

		taskID := ""
		for _, line := range strings.Split(string(out1), "\n") {
			if strings.HasPrefix(line, "Task ID:") {
				taskID = strings.TrimSpace(strings.TrimPrefix(line, "Task ID:"))
				break
			}
		}
		if taskID == "" {
			t.Fatalf("expected Task ID in output, got:\n%s", string(out1))
		}

		cmd2 := runCLI("send", "Followup", "-u", sutURL, "--task", taskID, "--strict", "--output", "json")
		out2, err := cmd2.CombinedOutput()
		if err == nil {
			t.Errorf("expected strict mode failure on completed task, got success:\n%s", string(out2))
		}
		if !strings.Contains(string(out2), "FAILED_PRECONDITION") {
			t.Errorf("expected FAILED_PRECONDITION error code, got:\n%s", string(out2))
		}
	})

	t.Run("ListTasksColumns", func(t *testing.T) {
		// Send task with auth so it is owned by Admin
		cmd1 := runCLI("send", "Admin task", "-u", sutURL, "--auth", "Bearer secret-token", "--wait")
		if out, err := cmd1.CombinedOutput(); err != nil {
			t.Fatalf("send with auth failed: %v\nOutput: %s", err, out)
		}

		cmd2 := runCLI("list", "tasks", "-u", sutURL, "--auth", "Bearer secret-token")
		out, err := cmd2.CombinedOutput()
		if err != nil {
			t.Fatalf("list tasks failed: %v\nOutput: %s", err, out)
		}
		if !strings.Contains(string(out), "CONTEXT ID") {
			t.Errorf("expected CONTEXT ID column in list tasks output, got:\n%s", string(out))
		}
	})

	t.Run("DirectoryGuard", func(t *testing.T) {
		cmd := runCLI("send", "test", "-u", sutURL, "-d", "json")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Errorf("expected error for -d json, got success:\n%s", string(out))
		}
		if !strings.Contains(string(out), "invalid directory name") {
			t.Errorf("expected directory guard error message, got:\n%s", string(out))
		}
	})
}
