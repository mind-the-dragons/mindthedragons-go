// What a server remembers about the switches between one start and the next.
//
// A server that has just started does not know which switches are on in the Mind the Dragons
// app until the ingest service has answered once. A server that is started for each chat, as one
// over standard input and output is, would then never list what a switch adds. So a server that
// allows the switches keeps which of them are on in a small file in the cache folder of the
// computer it runs on, and a server that starts reads it at once. The file holds six yes-or-no
// values and a time, and nothing else. What it says counts for 30 days at most, and what the
// service says replaces it.

package mindthedragons

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

const (
	// What is remembered is written again when it changed, and otherwise this often.
	rememberAgain = time.Hour
	// What is remembered is a few words. A longer file is not ours and is not read.
	maxRemembered = 1000
)

type rememberedSwitches struct {
	Intent   bool  `json:"intent"`
	Model    bool  `json:"model"`
	Like     bool  `json:"like"`
	Missing  bool  `json:"missing"`
	Feedback bool  `json:"feedback"`
	Errors   bool  `json:"errors"`
	At       int64 `json:"at"`
}

// memoryFolder is the folder the file is kept in. Empty when the computer has no cache folder.
func memoryFolder() string {
	folder, err := os.UserCacheDir()
	if err != nil || folder == "" {
		return ""
	}
	return filepath.Join(folder, "mindthedragons")
}

// useMemory tells the recorder where to remember the switches, and reads what an earlier start
// knew. It is called once, when the server is given to the one line, never during a call.
func (r *Recorder) useMemory(folder string, endpoint string) {
	defer func() { _ = recover() }()
	if folder == "" {
		return
	}
	// The name holds a fingerprint of the server's key, so that it cannot be guessed and holds nothing of the key.
	sum := sha256.Sum256([]byte("mindthedragons-settings-v1\n" + endpoint + "\n" + r.key))
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.noValues {
		return
	}
	r.memoryFile = filepath.Join(folder, "switches-"+hex.EncodeToString(sum[:16])+".json")
	if r.known {
		return
	}
	text, err := os.ReadFile(r.memoryFile)
	if err != nil || len(text) > maxRemembered {
		return
	}
	var said rememberedSwitches
	if json.Unmarshal(text, &said) != nil || said.At <= 0 {
		return
	}
	// What is remembered is not used when it is too old or says it is from the future.
	at := time.UnixMilli(said.At)
	if age := r.now().Sub(at); age < -5*time.Minute || age > remembered {
		return
	}
	r.intentOn, r.modelOn, r.likeOn, r.missingOn, r.feedbackOn, r.errorsOn = said.Intent, said.Model, said.Like, said.Missing, said.Feedback, said.Errors
	r.known = true
	r.knownAt = at
}

// remember writes which switches are on to the file. It is called after the service said so, on
// the Hatchling's goroutine. It writes when something changed, and otherwise once an hour. It never panics.
func (r *Recorder) remember() {
	defer func() { _ = recover() }()
	r.mu.Lock()
	file := r.memoryFile
	said := rememberedSwitches{Intent: r.intentOn, Model: r.modelOn, Like: r.likeOn, Missing: r.missingOn, Feedback: r.feedbackOn, Errors: r.errorsOn}
	now := r.now()
	unchanged := said == r.rememberedWhat && now.Sub(r.rememberedAt) < rememberAgain
	r.mu.Unlock()
	if file == "" || unchanged {
		return
	}
	written := said
	written.At = now.UnixMilli()
	text, err := json.Marshal(written)
	if err != nil || os.MkdirAll(filepath.Dir(file), 0o700) != nil {
		return
	}
	// Written under another name first, so that a server that starts never reads half a file.
	draft := file + ".tmp"
	if os.WriteFile(draft, text, 0o600) != nil || os.Rename(draft, file) != nil {
		_ = os.Remove(draft)
		return
	}
	// Noted only once it is written, so that a write that failed is tried again.
	r.mu.Lock()
	r.rememberedWhat, r.rememberedAt = said, now
	r.mu.Unlock()
}
