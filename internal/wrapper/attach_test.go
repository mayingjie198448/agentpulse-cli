package wrapper_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mayingjie198448/agentpulse-cli/internal/config"
	"github.com/mayingjie198448/agentpulse-cli/internal/model"
	"github.com/mayingjie198448/agentpulse-cli/internal/store/mqtt"
	"github.com/mayingjie198448/agentpulse-cli/internal/wrapper"
)

func boolPtr(b bool) *bool {
	return &b
}

// lockedBuffer is a bytes.Buffer safe for concurrent Write (scan goroutine)
// and String (test goroutine).
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func getLastPublished(mock *mockMQTTClient, topic string) *publishedMsg {
	all := mock.GetPublished()
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].Topic == topic {
			return &all[i]
		}
	}
	return nil
}

func TestTokenizeCommandLine(t *testing.T) {
	tests := []struct {
		input    string
		expected []string
	}{
		{
			input:    "agy -p 'fix database connection'",
			expected: []string{"agy", "-p", "fix database connection"},
		},
		{
			input:    `opencode run --prompt "refactor store"`,
			expected: []string{"opencode", "run", "--prompt", "refactor store"},
		},
		{
			input:    `agy -p line1\012line2`,
			expected: []string{"agy", "-p", "line1\nline2"},
		},
		{
			input:    "  /usr/local/bin/agy   --flag   val  ",
			expected: []string{"/usr/local/bin/agy", "--flag", "val"},
		},
	}

	for _, tt := range tests {
		got := wrapper.TokenizeCommandLine(tt.input)
		if len(got) != len(tt.expected) {
			t.Fatalf("TokenizeCommandLine(%q) returned %d tokens, expected %d: %v", tt.input, len(got), len(tt.expected), got)
		}
		for i := range got {
			if got[i] != tt.expected[i] {
				t.Errorf("token %d mismatch: got %q, expected %q", i, got[i], tt.expected[i])
			}
		}
	}
}

func TestMatchAgentProcess(t *testing.T) {
	agents := []config.AgentConfig{
		{
			ID:      "agy",
			Alias:   []string{"agy"},
			Enabled: boolPtr(true),
		},
		{
			ID:      "opencode",
			Alias:   []string{"op", "opencode"},
			Enabled: boolPtr(true),
		},
		{
			ID:      "disabled-agent",
			Alias:   []string{"dis"},
			Enabled: boolPtr(false),
		},
		{
			ID:      "custom-tool",
			Path:    "/opt/bin/my-tool",
			Enabled: boolPtr(true),
		},
	}

	selfPID := 1000
	dispatchPIDs := map[int]bool{2000: true}
	isDispatch := func(pid int) bool { return dispatchPIDs[pid] }

	tests := []struct {
		name      string
		proc      wrapper.ProcessInfo
		wantMatch bool
		wantAgID  string
	}{
		{
			name: "valid bare agy",
			proc: wrapper.ProcessInfo{
				PID:  1234,
				PPID: 1,
				Args: []string{"/usr/local/bin/agy", "-p", "Fix auth bug"},
			},
			wantMatch: true,
			wantAgID:  "agy",
		},
		{
			name: "valid bare opencode alias op",
			proc: wrapper.ProcessInfo{
				PID:  1235,
				PPID: 1,
				Args: []string{"op", "-p", "Refactor module"},
			},
			wantMatch: true,
			wantAgID:  "opencode",
		},
		{
			name: "custom tool path match",
			proc: wrapper.ProcessInfo{
				PID:  1236,
				PPID: 1,
				Args: []string{"/opt/bin/my-tool", "--run"},
			},
			wantMatch: true,
			wantAgID:  "custom-tool",
		},
		{
			name: "disabled agent ignored",
			proc: wrapper.ProcessInfo{
				PID:  1237,
				PPID: 1,
				Args: []string{"disabled-agent", "task"},
			},
			wantMatch: false,
		},
		{
			name: "self PID ignored",
			proc: wrapper.ProcessInfo{
				PID:  selfPID,
				PPID: 1,
				Args: []string{"agy", "-p", "test"},
			},
			wantMatch: false,
		},
		{
			name: "child of self ignored",
			proc: wrapper.ProcessInfo{
				PID:  1238,
				PPID: selfPID,
				Args: []string{"agy", "-p", "test"},
			},
			wantMatch: false,
		},
		{
			name: "tracked dispatch PID ignored",
			proc: wrapper.ProcessInfo{
				PID:  2000,
				PPID: 1,
				Args: []string{"agy", "-p", "dispatch task"},
			},
			wantMatch: false,
		},
		{
			name: "grep ignored",
			proc: wrapper.ProcessInfo{
				PID:  1239,
				PPID: 1,
				Args: []string{"grep", "agy", "main.go"},
			},
			wantMatch: false,
		},
		{
			name: "vim ignored",
			proc: wrapper.ProcessInfo{
				PID:  1240,
				PPID: 1,
				Args: []string{"vim", "internal/agy.go"},
			},
			wantMatch: false,
		},
		{
			name: "agentpulse dispatch ignored",
			proc: wrapper.ProcessInfo{
				PID:  1241,
				PPID: 1,
				Args: []string{"agentpulse", "dispatch", "agy", "--", "-p", "test"},
			},
			wantMatch: false,
		},
		{
			name: "test binary ignored",
			proc: wrapper.ProcessInfo{
				PID:  1242,
				PPID: 1,
				Args: []string{"wrapper.test", "-test.run", "TestSomething"},
			},
			wantMatch: false,
		},
		{
			name: "windows exe suffix matches agent id",
			proc: wrapper.ProcessInfo{
				PID:  1243,
				PPID: 1,
				Args: []string{"C:/bin/agy.exe", "-p", "task"},
			},
			wantMatch: true,
			wantAgID:  "agy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ag, matched := wrapper.MatchAgentProcess(tt.proc, agents, isDispatch, selfPID)
			if matched != tt.wantMatch {
				t.Fatalf("MatchAgentProcess: got match %v, want %v", matched, tt.wantMatch)
			}
			if matched && ag.ID != tt.wantAgID {
				t.Errorf("matched agent ID mismatch: got %q, want %q", ag.ID, tt.wantAgID)
			}
		})
	}
}

func TestGenerateAttachJobID(t *testing.T) {
	st := time.Unix(1700000000, 0)
	id1 := wrapper.GenerateAttachJobID("agy", 54321, st)
	expected := "job-attach-agy-54321-1700000000"
	if id1 != expected {
		t.Errorf("expected %q, got %q", expected, id1)
	}

	id2 := wrapper.GenerateAttachJobID("opencode", 1234, time.Time{})
	expected2 := "job-attach-opencode-1234"
	if id2 != expected2 {
		t.Errorf("expected %q, got %q", expected2, id2)
	}
}

func TestAttachManager_Lifecycle_Mock(t *testing.T) {
	mockClient := newMockMQTTClient()
	tmpDir := t.TempDir()
	logDir := filepath.Join(tmpDir, "logs")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatalf("failed to create log dir: %v", err)
	}

	testPID := 98765
	logFilePath := filepath.Join(logDir, "cli-20261106_120000.log")
	initialLogContent := fmt.Sprintf("I1106 12:00:00.000000 1 server.go:2048] Starting language server process with pid %d\nI1106 12:00:01.000000 1 server.go:1000] Initializing agent environment...\n", testPID)
	if err := os.WriteFile(logFilePath, []byte(initialLogContent), 0644); err != nil {
		t.Fatalf("failed to write mock log: %v", err)
	}

	var procAliveMu sync.Mutex
	procAlive := true
	isAlive := func(pid int) bool {
		procAliveMu.Lock()
		defer procAliveMu.Unlock()
		return procAlive
	}

	startTime := time.Now().Add(-10 * time.Second).UTC()
	mockProcs := []wrapper.ProcessInfo{
		{
			PID:       testPID,
			PPID:      1,
			StartTime: startTime,
			Args:      []string{"agy", "-p", "Fix user login race condition"},
			Cwd:       "/tmp/project",
		},
	}

	mockLister := func(ctx context.Context) ([]wrapper.ProcessInfo, error) {
		procAliveMu.Lock()
		alive := procAlive
		procAliveMu.Unlock()
		if alive {
			return mockProcs, nil
		}
		return nil, nil
	}

	var countChanges int
	var countMu sync.Mutex
	onCountChange := func() {
		countMu.Lock()
		countChanges++
		countMu.Unlock()
	}

	agents := []config.AgentConfig{
		{
			ID:      "agy",
			Alias:   []string{"agy"},
			Enabled: boolPtr(true),
		},
	}

	mgr := wrapper.NewAttachManager(wrapper.AttachManagerConfig{
		MachineID:          "test-mac-box",
		MQTTClient:         mockClient,
		Agents:             agents,
		ScanInterval:       50 * time.Millisecond,
		ProcessLister:      mockLister,
		IsProcessAlive:     isAlive,
		ProcessExitChecker: func(pid int) (int, bool) { return 0, true },
		AgyLogDir:          logDir,
		Quiet:              true,
		OnJobCountChange:   onCountChange,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr.Start(ctx)

	expectedJobID := wrapper.GenerateAttachJobID("agy", testPID, startTime)
	statusTopic := mqtt.JobStatusTopic("test-mac-box", expectedJobID)
	logsTopic := mqtt.JobLogsTopic("test-mac-box", expectedJobID)

	// 1. Wait for initial running status to be published
	var initialJob model.Job
	for i := 0; i < 20; i++ {
		pub := getLastPublished(mockClient, statusTopic)
		if pub != nil {
			if err := json.Unmarshal(pub.Payload, &initialJob); err == nil && initialJob.Status == model.StatusRunning {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	if initialJob.Status != model.StatusRunning {
		t.Fatalf("expected initial job status running, got %q", initialJob.Status)
	}
	if initialJob.Title != "Fix user login race condition" {
		t.Errorf("expected title from prompt flag, got %q", initialJob.Title)
	}
	if mgr.ActiveCount() != 1 {
		t.Errorf("expected active count 1, got %d", mgr.ActiveCount())
	}

	// 2. Check initial log entry published
	var logPub *publishedMsg
	for i := 0; i < 20; i++ {
		pub := getLastPublished(mockClient, logsTopic)
		if pub != nil {
			logPub = pub
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if logPub == nil {
		t.Fatalf("expected log entry published to %s", logsTopic)
	}

	// 3. Append log line with progress update to mock log file
	f, err := os.OpenFile(logFilePath, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatalf("failed to open log file for append: %v", err)
	}
	_, _ = f.WriteString("I1106 12:00:02.000000 1 task.go:50] Progress: 50%\n")
	_ = f.Close()

	// Wait for progress update to reflect in status publication
	var updatedJob model.Job
	for i := 0; i < 20; i++ {
		pub := getLastPublished(mockClient, statusTopic)
		if pub != nil {
			_ = json.Unmarshal(pub.Payload, &updatedJob)
			if updatedJob.Progress >= 50.0 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if updatedJob.Progress < 50.0 {
		t.Errorf("expected progress >= 50.0, got %f", updatedJob.Progress)
	}

	// 4. Simulate process exit
	procAliveMu.Lock()
	procAlive = false
	procAliveMu.Unlock()

	// Wait for final done status
	var finalJob model.Job
	for i := 0; i < 30; i++ {
		pub := getLastPublished(mockClient, statusTopic)
		if pub != nil {
			_ = json.Unmarshal(pub.Payload, &finalJob)
			if finalJob.Status == model.StatusDone {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	if finalJob.Status != model.StatusDone {
		t.Fatalf("expected final status done, got %q", finalJob.Status)
	}
	if finalJob.Progress != 100.0 {
		t.Errorf("expected final progress 100.0, got %f", finalJob.Progress)
	}
	if mgr.ActiveCount() != 0 {
		t.Errorf("expected active count 0 after process exit, got %d", mgr.ActiveCount())
	}

	// 5. Verify alert was published to notifications topic
	alertPub := getLastPublished(mockClient, "agentpulse/v1/notifications/alerts")
	if alertPub == nil {
		t.Fatalf("expected completion alert published to agentpulse/v1/notifications/alerts")
	}

	mgr.Stop()
}

func TestAttachManager_DisabledAgentNotScooped(t *testing.T) {
	mockClient := newMockMQTTClient()
	agents := []config.AgentConfig{
		{
			ID:      "opencode",
			Alias:   []string{"opencode"},
			Enabled: boolPtr(false),
		},
	}

	mockProcs := []wrapper.ProcessInfo{
		{
			PID:  77777,
			PPID: 1,
			Args: []string{"opencode", "run", "--prompt", "disabled task"},
		},
	}

	mockLister := func(ctx context.Context) ([]wrapper.ProcessInfo, error) {
		return mockProcs, nil
	}

	mgr := wrapper.NewAttachManager(wrapper.AttachManagerConfig{
		MachineID:     "test-box",
		MQTTClient:    mockClient,
		Agents:        agents,
		ScanInterval:  30 * time.Millisecond,
		ProcessLister: mockLister,
		IsProcessAlive: func(pid int) bool {
			return true
		},
		Quiet: true,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr.Start(ctx)
	time.Sleep(100 * time.Millisecond)

	if mgr.ActiveCount() != 0 {
		t.Errorf("expected 0 active jobs for disabled agent, got %d", mgr.ActiveCount())
	}

	mgr.Stop()
}

func TestListener_WithBareAttach(t *testing.T) {
	mockClient := newMockMQTTClient()
	tmpDir := t.TempDir()
	statusFile := filepath.Join(tmpDir, "status.json")

	testPID := 88888
	startTime := time.Now().Add(-5 * time.Second).UTC()
	mockProcs := []wrapper.ProcessInfo{
		{
			PID:       testPID,
			PPID:      1,
			StartTime: startTime,
			Args:      []string{"agy", "-p", "Bare listener task"},
		},
	}

	var procAliveMu sync.Mutex
	procAlive := true
	isAlive := func(pid int) bool {
		procAliveMu.Lock()
		defer procAliveMu.Unlock()
		return procAlive
	}

	mockLister := func(ctx context.Context) ([]wrapper.ProcessInfo, error) {
		procAliveMu.Lock()
		alive := procAlive
		procAliveMu.Unlock()
		if alive {
			return mockProcs, nil
		}
		return nil, nil
	}

	agents := []config.AgentConfig{
		{
			ID:      "agy",
			Alias:   []string{"agy"},
			Enabled: boolPtr(true),
		},
	}

	l, err := wrapper.NewListener(wrapper.ListenerConfig{
		MachineID:          "listener-node",
		MachineName:        "Listener Node",
		HeartbeatInterval:  100 * time.Millisecond,
		StatusFile:         statusFile,
		MQTTClient:         mockClient,
		Quiet:              true,
		Agents:             agents,
		AttachScanInterval: 40 * time.Millisecond,
		ProcessLister:      mockLister,
		IsProcessAlive:     isAlive,
		ProcessExitChecker: func(pid int) (int, bool) { return 0, true },
	})
	if err != nil {
		t.Fatalf("failed to create listener: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- l.Run(ctx)
	}()

	// Wait for listener to discover bare process and reflect in machine heartbeat
	jobID := wrapper.GenerateAttachJobID("agy", testPID, startTime)
	jobTopic := mqtt.JobStatusTopic("listener-node", jobID)
	machTopic := mqtt.MachineStatusTopic("listener-node")

	var jobPub *publishedMsg
	for i := 0; i < 30; i++ {
		if pub := getLastPublished(mockClient, jobTopic); pub != nil {
			jobPub = pub
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if jobPub == nil {
		t.Fatalf("expected job status published on %s", jobTopic)
	}

	// Verify machine status reflects job_count >= 1
	var mach model.Machine
	for i := 0; i < 20; i++ {
		if pub := getLastPublished(mockClient, machTopic); pub != nil {
			_ = json.Unmarshal(pub.Payload, &mach)
			if mach.JobCount >= 1 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if mach.JobCount < 1 {
		t.Errorf("expected machine job_count >= 1 with bare attach, got %d", mach.JobCount)
	}

	// Terminate the process
	procAliveMu.Lock()
	procAlive = false
	procAliveMu.Unlock()

	// Wait for job to finalize
	var finalJob model.Job
	for i := 0; i < 30; i++ {
		if pub := getLastPublished(mockClient, jobTopic); pub != nil {
			_ = json.Unmarshal(pub.Payload, &finalJob)
			if finalJob.Status == model.StatusDone {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if finalJob.Status != model.StatusDone {
		t.Errorf("expected job done, got %q", finalJob.Status)
	}

	l.Stop()
	cancel()
	<-errCh
}

// TestAttachManager_ExitNonZero_MarkedFailed verifies that when a bare agent process exits
// with a non-zero exit code (e.g. exit=7), AttachManager marks the job as FAILED (status != DONE)
// and records the non-zero exit code in the Error field, preventing false positive completion.
func TestAttachManager_ExitNonZero_MarkedFailed(t *testing.T) {
	mockClient := newMockMQTTClient()
	tmpDir := t.TempDir()
	logDir := filepath.Join(tmpDir, "log")
	_ = os.MkdirAll(logDir, 0755)

	testPID := 88801
	var procAliveMu sync.Mutex
	procAlive := true
	isAlive := func(pid int) bool {
		procAliveMu.Lock()
		defer procAliveMu.Unlock()
		return procAlive
	}

	startTime := time.Now().Add(-5 * time.Second).UTC()
	mockProcs := []wrapper.ProcessInfo{
		{
			PID:       testPID,
			PPID:      1,
			StartTime: startTime,
			Args:      []string{"agy", "-p", "Failing task simulation"},
			Cwd:       "/tmp/project",
		},
	}

	mockLister := func(ctx context.Context) ([]wrapper.ProcessInfo, error) {
		procAliveMu.Lock()
		alive := procAlive
		procAliveMu.Unlock()
		if alive {
			return mockProcs, nil
		}
		return nil, nil
	}

	agents := []config.AgentConfig{
		{
			ID:      "agy",
			Alias:   []string{"agy"},
			Enabled: boolPtr(true),
		},
	}

	mgr := wrapper.NewAttachManager(wrapper.AttachManagerConfig{
		MachineID:      "test-box-fail",
		MQTTClient:     mockClient,
		Agents:         agents,
		ScanInterval:   40 * time.Millisecond,
		ProcessLister:  mockLister,
		IsProcessAlive: isAlive,
		ProcessExitChecker: func(pid int) (int, bool) {
			// Simulate exit code 7 (exact reproduction case)
			return 7, true
		},
		AgyLogDir: logDir,
		Quiet:     true,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr.Start(ctx)

	expectedJobID := wrapper.GenerateAttachJobID("agy", testPID, startTime)
	statusTopic := mqtt.JobStatusTopic("test-box-fail", expectedJobID)

	// 1. Wait for initial running status
	var runningJob model.Job
	for i := 0; i < 20; i++ {
		pub := getLastPublished(mockClient, statusTopic)
		if pub != nil {
			if err := json.Unmarshal(pub.Payload, &runningJob); err == nil && runningJob.Status == model.StatusRunning {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	if runningJob.Status != model.StatusRunning {
		t.Fatalf("expected running job, got %q", runningJob.Status)
	}

	// 2. Terminate the process (exit=7)
	procAliveMu.Lock()
	procAlive = false
	procAliveMu.Unlock()

	// 3. Wait for finalized job status
	var finalJob model.Job
	for i := 0; i < 30; i++ {
		pub := getLastPublished(mockClient, statusTopic)
		if pub != nil {
			_ = json.Unmarshal(pub.Payload, &finalJob)
			if finalJob.Status == model.StatusFailed {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}

	if finalJob.Status == model.StatusDone {
		t.Fatalf("regression failed: job with exit=7 must NOT be marked DONE!")
	}
	if finalJob.Status != model.StatusFailed {
		t.Fatalf("expected job status failed, got %q", finalJob.Status)
	}
	if !strings.Contains(finalJob.Error, "退出码 7") {
		t.Errorf("expected error to mention exit code 7, got %q", finalJob.Error)
	}
	if finalJob.Progress == 100.0 {
		t.Errorf("failed job progress must not be blindly set to 100.0, got %f", finalJob.Progress)
	}

	mgr.Stop()
}

// TestAttachManager_ExitUnknown_MarkedFailed verifies that when a process disappears
// and its exit code cannot be determined (and no reliable success evidence exists),
// AttachManager conservatively marks it FAILED (status != DONE) and sets a clear
// Chinese explanation rather than treating uncertainty as DONE.
func TestAttachManager_ExitUnknown_MarkedFailed(t *testing.T) {
	mockClient := newMockMQTTClient()
	tmpDir := t.TempDir()
	logDir := filepath.Join(tmpDir, "log")
	_ = os.MkdirAll(logDir, 0755)

	testPID := 88802
	var procAliveMu sync.Mutex
	procAlive := true
	isAlive := func(pid int) bool {
		procAliveMu.Lock()
		defer procAliveMu.Unlock()
		return procAlive
	}

	startTime := time.Now().Add(-5 * time.Second).UTC()
	mockProcs := []wrapper.ProcessInfo{
		{
			PID:       testPID,
			PPID:      1,
			StartTime: startTime,
			Args:      []string{"agy", "-p", "Unobservable termination task"},
			Cwd:       "/tmp/project",
		},
	}

	mockLister := func(ctx context.Context) ([]wrapper.ProcessInfo, error) {
		procAliveMu.Lock()
		alive := procAlive
		procAliveMu.Unlock()
		if alive {
			return mockProcs, nil
		}
		return nil, nil
	}

	agents := []config.AgentConfig{
		{
			ID:      "agy",
			Alias:   []string{"agy"},
			Enabled: boolPtr(true),
		},
	}

	mgr := wrapper.NewAttachManager(wrapper.AttachManagerConfig{
		MachineID:      "test-box-unknown",
		MQTTClient:     mockClient,
		Agents:         agents,
		ScanInterval:   40 * time.Millisecond,
		ProcessLister:  mockLister,
		IsProcessAlive: isAlive,
		// No ProcessExitChecker configured -> exit code cannot be determined
		ProcessExitChecker: nil,
		AgyLogDir:          logDir,
		Quiet:              true,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr.Start(ctx)

	expectedJobID := wrapper.GenerateAttachJobID("agy", testPID, startTime)
	statusTopic := mqtt.JobStatusTopic("test-box-unknown", expectedJobID)

	// 1. Wait for running
	var runningJob model.Job
	for i := 0; i < 20; i++ {
		pub := getLastPublished(mockClient, statusTopic)
		if pub != nil {
			if err := json.Unmarshal(pub.Payload, &runningJob); err == nil && runningJob.Status == model.StatusRunning {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	if runningJob.Status != model.StatusRunning {
		t.Fatalf("expected running job, got %q", runningJob.Status)
	}

	// 2. Process disappears
	procAliveMu.Lock()
	procAlive = false
	procAliveMu.Unlock()

	// 3. Wait for finalized job status
	var finalJob model.Job
	for i := 0; i < 30; i++ {
		pub := getLastPublished(mockClient, statusTopic)
		if pub != nil {
			_ = json.Unmarshal(pub.Payload, &finalJob)
			if finalJob.Status == model.StatusFailed {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}

	if finalJob.Status == model.StatusDone {
		t.Fatalf("regression failed: job with undetermined exit code must NOT be marked DONE!")
	}
	if finalJob.Status != model.StatusFailed {
		t.Fatalf("expected job status failed, got %q", finalJob.Status)
	}
	if !strings.Contains(finalJob.Error, "无法判定退出码") {
		t.Errorf("expected error to state 无法判定退出码, got %q", finalJob.Error)
	}

	mgr.Stop()
}

// TestAttachManager_PIDAllowlist_Isolation verifies that injecting PIDAllowlist
// completely isolates tests from scanning or attaching to other running processes
// on the developer host machine (such as parallel coding processes PID 3445/3456).
func TestAttachManager_PIDAllowlist_Isolation(t *testing.T) {
	mockClient := newMockMQTTClient()

	// StartTime and Cwd are supplied by the mock. Leaving them empty would
	// fall through to host ps/lsof for these fictional PIDs.
	mockStart := time.Unix(1700000000, 0).UTC()
	mockProcs := []wrapper.ProcessInfo{
		{
			PID:       12345,
			PPID:      1,
			StartTime: mockStart,
			Cwd:       "/isolation/allowed",
			Args:      []string{"agy", "-p", "Allowed test task"},
		},
		{
			PID:       3445,
			PPID:      1,
			StartTime: mockStart,
			Cwd:       "/isolation/bypass-a",
			Args:      []string{"agy", "-p", "Real developer secret prompt sk-SECRET-1"},
		},
		{
			PID:       3456,
			PPID:      1,
			StartTime: mockStart,
			Cwd:       "/isolation/bypass-b",
			Args:      []string{"agy", "-p", "Another developer session sk-SECRET-2"},
		},
	}

	mockLister := func(ctx context.Context) ([]wrapper.ProcessInfo, error) {
		return mockProcs, nil
	}

	agents := []config.AgentConfig{
		{
			ID:      "agy",
			Alias:   []string{"agy"},
			Enabled: boolPtr(true),
		},
	}

	mgr := wrapper.NewAttachManager(wrapper.AttachManagerConfig{
		MachineID:     "isolated-node",
		MQTTClient:    mockClient,
		Agents:        agents,
		ScanInterval:  40 * time.Millisecond,
		ProcessLister: mockLister,
		IsProcessAlive: func(pid int) bool {
			return true
		},
		PIDAllowlist: []int{12345}, // Only allow PID 12345!
		Quiet:        true,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr.Start(ctx)

	// Wait for scan to execute
	time.Sleep(150 * time.Millisecond)

	// Verify only PID 12345 was attached
	if mgr.ActiveCount() != 1 {
		t.Fatalf("expected exactly 1 active job, got %d", mgr.ActiveCount())
	}

	// Verify that PID 3445 and 3456 were NEVER published
	allPubs := mockClient.GetPublished()
	for _, pub := range allPubs {
		payloadStr := string(pub.Payload)
		if strings.Contains(payloadStr, "3445") || strings.Contains(payloadStr, "3456") {
			t.Fatalf("forbidden: leaked unallowed PID 3445/3456 into published MQTT payload: %s", payloadStr)
		}
		if strings.Contains(payloadStr, "SECRET") {
			t.Fatalf("forbidden: leaked prompt into published MQTT payload: %s", payloadStr)
		}
	}

	mgr.Stop()
}

// TestAttachManager_ContextCancelled_Interrupted verifies that when monitoring
// is stopped/cancelled externally, the job is marked FAILED with an interruption error.
func TestAttachManager_ContextCancelled_Interrupted(t *testing.T) {
	mockClient := newMockMQTTClient()
	testPID := 88803
	startTime := time.Now().Add(-2 * time.Second).UTC()

	mockProcs := []wrapper.ProcessInfo{
		{
			PID:       testPID,
			PPID:      1,
			StartTime: startTime,
			Args:      []string{"agy", "-p", "Interrupted task"},
		},
	}

	agents := []config.AgentConfig{
		{
			ID:      "agy",
			Alias:   []string{"agy"},
			Enabled: boolPtr(true),
		},
	}

	mgr := wrapper.NewAttachManager(wrapper.AttachManagerConfig{
		MachineID:      "test-box-cancel",
		MQTTClient:     mockClient,
		Agents:         agents,
		ScanInterval:   40 * time.Millisecond,
		ProcessLister:  func(ctx context.Context) ([]wrapper.ProcessInfo, error) { return mockProcs, nil },
		IsProcessAlive: func(pid int) bool { return true }, // Still alive
		Quiet:          true,
	})

	ctx, cancel := context.WithCancel(context.Background())

	mgr.Start(ctx)

	expectedJobID := wrapper.GenerateAttachJobID("agy", testPID, startTime)
	statusTopic := mqtt.JobStatusTopic("test-box-cancel", expectedJobID)

	// Wait for running status
	for i := 0; i < 20; i++ {
		pub := getLastPublished(mockClient, statusTopic)
		if pub != nil {
			var j model.Job
			if err := json.Unmarshal(pub.Payload, &j); err == nil && j.Status == model.StatusRunning {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}

	// Cancel context to simulate daemon shutdown
	cancel()

	// Wait for finalized status
	var finalJob model.Job
	for i := 0; i < 30; i++ {
		pub := getLastPublished(mockClient, statusTopic)
		if pub != nil {
			_ = json.Unmarshal(pub.Payload, &finalJob)
			if finalJob.Status == model.StatusFailed {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}

	if finalJob.Status != model.StatusFailed {
		t.Fatalf("expected job status failed after cancellation, got %q", finalJob.Status)
	}
	if !strings.Contains(finalJob.Error, "中断") && !strings.Contains(finalJob.Error, "停止") {
		t.Errorf("expected error to indicate interruption, got %q", finalJob.Error)
	}

	mgr.Stop()
}

func TestParsePIDAllowlist(t *testing.T) {
	tests := []struct {
		input    string
		expected []int
	}{
		{"100, 200,300", []int{100, 200, 300}},
		{"400 500;600\n700", []int{400, 500, 600, 700}},
		{"", nil},
		{"abc, -1, 0, 800", []int{800}},
	}

	for _, tt := range tests {
		got := wrapper.ParsePIDAllowlist(tt.input)
		if len(got) != len(tt.expected) {
			t.Fatalf("ParsePIDAllowlist(%q) returned %d items, want %d", tt.input, len(got), len(tt.expected))
		}
		for i := range got {
			if got[i] != tt.expected[i] {
				t.Errorf("ParsePIDAllowlist(%q)[%d] = %d, want %d", tt.input, i, got[i], tt.expected[i])
			}
		}
	}
}

// TestResolveProcessStartTimeUsesLocalZone pins issue #60 (B1): ps lstart has
// no zone and prints local wall-clock time, so it must parse in time.Local.
// The zone swap runs in a helper subprocess: writing the global time.Local
// in the test process races under -race with time.Now() in goroutines left
// over from other tests. The assertion is unchanged: local 10:00 UTC+8 must
// resolve to 02:00 UTC.
func TestResolveProcessStartTimeUsesLocalZone(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperResolveInZone$")
	cmd.Env = append(os.Environ(), "AGENTPULSE_WANT_HELPER_PROCESS=1")
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			t.Fatalf("zone helper failed: %v: %s", err, ee.Stderr)
		}
		t.Fatalf("zone helper failed: %v", err)
	}
	got, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("helper output %q is not a timestamp: %v", out, err)
	}
	want := time.Date(2026, 11, 27, 2, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("ResolveProcessStartTime = %s, want %s (local 10:00 UTC+8 minus 8h)", got.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	if got.Location() != time.UTC {
		t.Fatalf("result location = %v, want UTC", got.Location())
	}
}

// TestHelperResolveInZone swaps time.Local only inside this subprocess,
// resolves the faked ps lstart, and prints the resulting instant.
func TestHelperResolveInZone(t *testing.T) {
	if os.Getenv("AGENTPULSE_WANT_HELPER_PROCESS") != "1" {
		return
	}
	var psArgs []string
	restore := wrapper.SetIsolationHooksForTest(wrapper.IsolationHooks{
		CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			if name != "ps" {
				fmt.Fprintf(os.Stderr, "unexpected probe command %q\n", name)
				os.Exit(2)
			}
			psArgs = append([]string(nil), args...)
			// A fast native echo, not a nested test binary: the production
			// probe allows only 1s, and a -race test binary starts slower.
			if runtime.GOOS == "windows" {
				return exec.CommandContext(ctx, "cmd", "/c", "echo Fri Nov 27 10:00:00 2026")
			}
			return exec.CommandContext(ctx, "/bin/echo", "Fri Nov 27 10:00:00 2026")
		},
	})
	defer restore()

	prevLocal := time.Local
	time.Local = time.FixedZone("UTC+8", 8*3600)
	defer func() { time.Local = prevLocal }()

	got := wrapper.ResolveProcessStartTime(424242)
	if strings.Join(psArgs, " ") != "-p 424242 -o lstart=" {
		fmt.Fprintf(os.Stderr, "ps argv = %q, want targeted -p 424242 -o lstart=\n", psArgs)
		os.Exit(2)
	}
	fmt.Println(got.Format(time.RFC3339Nano))
	os.Exit(0)
}

// runPSScenario runs a ps-lister scenario in a helper subprocess so the test
// process never writes the package IO seams: under -race those writes have
// no happens-before edge with reads in log-tailer goroutines left over from
// manager tests.
func runPSScenario(t *testing.T, scenario string) ([]wrapper.ProcessInfo, string) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperPSListScenarios$")
	cmd.Env = append(os.Environ(), "AGENTPULSE_WANT_HELPER_PROCESS=1", "AGENTPULSE_PSCENARIO="+scenario)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ps scenario helper %q failed: %v", scenario, err)
	}
	var res struct {
		Procs []wrapper.ProcessInfo
		Err   string
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("ps scenario helper output %q: %v", out, err)
	}
	return res.Procs, res.Err
}

func TestHelperPSListScenarios(t *testing.T) {
	if os.Getenv("AGENTPULSE_WANT_HELPER_PROCESS") != "1" {
		return
	}
	helpers := map[string]string{
		"lines": "^TestHelperPSLines$",
		"fail":  "^TestHelperPSFail$",
		"gone":  "^TestHelperPSGone$",
	}
	helper, ok := helpers[os.Getenv("AGENTPULSE_PSCENARIO")]
	if !ok {
		os.Exit(2)
	}
	restore := wrapper.SetIsolationHooksForTest(wrapper.IsolationHooks{
		CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run="+helper)
			cmd.Env = append(os.Environ(), "AGENTPULSE_WANT_HELPER_PROCESS=1")
			return cmd
		},
	})
	defer restore()

	var procs []wrapper.ProcessInfo
	var err error
	if os.Getenv("AGENTPULSE_PSCENARIO") == "lines" {
		procs, err = wrapper.DefaultProcessLister(context.Background())
	} else {
		procs, err = wrapper.ListWithPSForTest(context.Background(), []int{424242})
	}
	res := struct {
		Procs []wrapper.ProcessInfo
		Err   string
	}{Procs: procs}
	if err != nil {
		res.Err = err.Error()
	}
	_ = json.NewEncoder(os.Stdout).Encode(res)
	os.Exit(0)
}

// TestDefaultProcessListerPPIDSubstring pins issue #63: a PPID whose digits
// occur inside the PID (e.g. PPID 1, PID 12345) must not truncate the args.
func TestDefaultProcessListerPPIDSubstring(t *testing.T) {
	procs, errStr := runPSScenario(t, "lines")
	if errStr != "" {
		t.Fatalf("DefaultProcessLister: %s", errStr)
	}
	if len(procs) != 2 {
		t.Fatalf("expected 2 processes, got %d", len(procs))
	}
	if procs[0].PID != 12345 || procs[0].PPID != 1 {
		t.Fatalf("first row pid/ppid = %d/%d, want 12345/1", procs[0].PID, procs[0].PPID)
	}
	if len(procs[0].Args) == 0 || procs[0].Args[0] != "/usr/local/bin/agy" {
		t.Fatalf("PPID=1 inside PID=12345 truncated args: got %q, want /usr/local/bin/agy", procs[0].Args)
	}
	if len(procs[1].Args) == 0 || procs[1].Args[0] != "/usr/local/bin/opencode" {
		t.Fatalf("second row args = %q, want /usr/local/bin/opencode", procs[1].Args)
	}
}

func TestHelperPSLines(t *testing.T) {
	if os.Getenv("AGENTPULSE_WANT_HELPER_PROCESS") != "1" {
		return
	}
	fmt.Fprint(os.Stdout, "12345     1 /usr/local/bin/agy -p task\n23456     1 /usr/local/bin/opencode run\n")
	os.Exit(0)
}

// TestListWithPSErrorSurfaced pins issue #63: a targeted ps failure with
// stderr output must propagate as an error, not be swallowed as "no
// processes". It exercises listWithPS directly so it is meaningful on every
// platform (the manager's allowlist path uses /proc on Linux and CIM on
// Windows, never ps).
func TestListWithPSErrorSurfaced(t *testing.T) {
	_, errStr := runPSScenario(t, "fail")
	if errStr == "" {
		t.Fatal("ps failure with stderr was silently swallowed, want an error")
	}
	if !strings.Contains(errStr, "failed to run ps") {
		t.Fatalf("error = %q, want it to wrap the ps failure", errStr)
	}
}

// TestListWithPSAllPIDsGoneIsEmpty pins the other half of issue #63: exit 1
// with empty stdout AND empty stderr legitimately means none of the requested
// PIDs exist and must stay a quiet empty result.
func TestListWithPSAllPIDsGoneIsEmpty(t *testing.T) {
	procs, errStr := runPSScenario(t, "gone")
	if errStr != "" {
		t.Fatalf("all-dead PID list must not error, got %s", errStr)
	}
	if len(procs) != 0 {
		t.Fatalf("all-dead PID list must be empty, got %d procs", len(procs))
	}
}

// TestAttachManagerScanErrorSurfaced pins issue #63 at the manager layer: a
// discovery error must be printed to Stderr. The lister is injected so the
// test does not depend on which platform-specific discovery path runs.
func TestAttachManagerScanErrorSurfaced(t *testing.T) {
	stderr := new(lockedBuffer)
	mgr := wrapper.NewAttachManager(wrapper.AttachManagerConfig{
		MachineID:    "scanerr-node",
		ScanInterval: 30 * time.Millisecond,
		ProcessLister: func(ctx context.Context) ([]wrapper.ProcessInfo, error) {
			return nil, errors.New("simulated discovery failure")
		},
		Agents:         []config.AgentConfig{{ID: "agy", Alias: []string{"agy"}, Enabled: boolPtr(true)}},
		IsProcessAlive: func(int) bool { return false },
		Stderr:         stderr,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(stderr.String(), "process scan error") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	mgr.Stop()

	if !strings.Contains(stderr.String(), "process scan error") {
		t.Fatalf("discovery error was silently swallowed, stderr=%q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "simulated discovery failure") {
		t.Fatalf("scan error must include the cause, stderr=%q", stderr.String())
	}
}

func TestHelperPSFail(t *testing.T) {
	if os.Getenv("AGENTPULSE_WANT_HELPER_PROCESS") != "1" {
		return
	}
	fmt.Fprint(os.Stderr, "ps: simulated failure\n")
	os.Exit(1)
}

func TestHelperPSGone(t *testing.T) {
	if os.Getenv("AGENTPULSE_WANT_HELPER_PROCESS") != "1" {
		return
	}
	os.Exit(1)
}
