package runner

// This file is a scripted fake ACP agent for testing the runner package.
//
// The test binary doubles as the fake agent.
// A test writes the agent script to a temp file and starts a Runner whose LaunchSpec points back to this binary.
// TestMain sees the fakeAgentEnv variable and plays the script over stdio instead of running tests.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

const (
	fakeAgentEnv      = "HANGAR_FAKE_AGENT_SCRIPT"
	fakeTranscriptEnv = "HANGAR_FAKE_AGENT_TRANSCRIPT"
)

// step is one action of a fake agent script. Await runs before Send.
type step struct {
	// Await reads messages until one with this method arrives, or any response when it is "response".
	Await string `json:"await,omitempty"`
	// Send writes one JSON-RPC message. "$ID" is replaced with the ID of the last awaited request.
	Send string `json:"send,omitempty"`
	// Hold reads until stdin closes, so the agent stays alive until it is stopped.
	Hold bool `json:"hold,omitempty"`
}

func TestMain(m *testing.M) {
	if script := os.Getenv(fakeAgentEnv); script != "" {
		err := runFakeAgent(script, os.Getenv(fakeTranscriptEnv))
		// Close stdout now: a race-enabled binary sleeps for a second before it exits.
		os.Stdout.Close()
		if err != nil {
			fmt.Fprintln(os.Stderr, "fake agent:", err)
			os.Exit(2)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runFakeAgent plays the script over stdio and exits when it ends or stdin closes.
// The transcript holds the agent's environment as its first line, then every message it read.
func runFakeAgent(scriptPath, transcriptPath string) error {
	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		return err
	}
	var script []step
	if err := json.Unmarshal(raw, &script); err != nil {
		return err
	}

	transcript, err := os.Create(transcriptPath)
	if err != nil {
		return err
	}
	defer transcript.Close()

	env, err := json.Marshal(os.Environ())
	if err != nil {
		return err
	}
	fmt.Fprintf(transcript, "%s\n", env)

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 10<<20)

	// read returns the next message, or false once stdin has closed.
	read := func() (id json.RawMessage, method string, ok bool) {
		if !in.Scan() {
			return nil, "", false
		}
		fmt.Fprintf(transcript, "%s\n", in.Bytes())

		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(in.Bytes(), &msg)
		return msg.ID, msg.Method, true
	}

	var lastID json.RawMessage
	for _, s := range script {
		for s.Await != "" {
			id, method, ok := read()
			if !ok {
				return nil
			}
			if method == s.Await {
				// A notification has no ID to answer.
				if id != nil {
					lastID = id
				}
				break
			}
			if s.Await == "response" && method == "" {
				break
			}
		}

		if s.Send != "" {
			fmt.Println(strings.ReplaceAll(s.Send, "$ID", string(lastID)))
		}

		for s.Hold {
			if _, _, ok := read(); !ok {
				return nil
			}
		}
	}

	return nil
}
