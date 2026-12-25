package agentwire

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ldp/internal/credential"
)

// 事件只保留固定协议事实，绝不保存执行信封、启动参数、秘密槽位或完整 HTTP 请求。
// 队列按已认证机器身份隔离，路径仅由摘要和数字序号组成。
type eventJournal struct {
	dir  string
	aead cipher.AEAD
}

func (s *StateStore) eventJournal() (eventJournal, error) {
	state, found, err := s.loadState()
	if err != nil {
		return eventJournal{}, err
	}
	defer state.destroy()
	if !found || state.pendingEnrollment() {
		return eventJournal{}, ErrIdentityUnavailable
	}
	dir := filepath.Join(s.directory, fmt.Sprintf("execution-events-%x", sha256.Sum256([]byte(state.AgentID))))
	if err := ensurePrivateDirectory(dir); err != nil {
		return eventJournal{}, err
	}
	key, err := s.loadOrCreateRootKey()
	if err != nil {
		return eventJournal{}, err
	}
	defer credential.Zero(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return eventJournal{}, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	return eventJournal{dir, aead}, err
}

func (j eventJournal) path(e ExecutionEvent) string {
	return filepath.Join(j.dir, fmt.Sprintf("%x-%020d-%x.evt", sha256.Sum256([]byte(e.ExecutionID)), e.EventSeq, sha256.Sum256([]byte(e.EventID))))
}

func (j eventJournal) put(e ExecutionEvent) error {
	if !validExecutionEvent(e) {
		return ErrProtocolRejected
	}
	b, err := json.Marshal(e)
	if err != nil {
		return ErrProtocolRejected
	}
	defer credential.Zero(b)
	if len(b) > 4<<20 {
		return ErrProtocolRejected
	}
	path := j.path(e)
	return writePrivateFileAtomically(path, j.aead.Seal(nil, nil, b, []byte(path)))
}

// AppendDurableExecutionEvent 返回是否已安全暂存。未确认时 Worker 仍需继续收集后续停止及结果证据。
func (s *StateStore) AppendDurableExecutionEvent(ctx context.Context, e ExecutionEvent) (bool, error) {
	j, err := s.eventJournal()
	if err != nil {
		return false, err
	}
	if err := j.put(e); err != nil {
		return false, err
	}
	if err := s.AppendExecutionEvent(ctx, e); err != nil {
		return true, err
	}
	err = removeConfirmedEvent(j.path(e))
	return err != nil, err
}

func removeConfirmedEvent(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *StateStore) ReplayExecutionEvents(ctx context.Context, boot string) error {
	j, err := s.eventJournal()
	if err != nil {
		return err
	}
	return j.replay(ctx, boot, s.AppendExecutionEvent)
}

func (j eventJournal) replay(ctx context.Context, boot string, send func(context.Context, ExecutionEvent) error) error {
	files, err := os.ReadDir(j.dir)
	if err != nil {
		return err
	}
	var first error
	var blocked string
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !strings.HasSuffix(file.Name(), ".evt") {
			continue
		}
		key, _, _ := strings.Cut(file.Name(), "-")
		if key == blocked {
			continue
		}
		path := filepath.Join(j.dir, file.Name())
		e, err := j.read(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			// 外层请求使用本次启动身份，进程证据中的原启动标识和事件标识保持不变。
			e.BootID, e.SentAt = boot, time.Now().UTC()
			err = send(ctx, e)
			if err == nil {
				err = removeConfirmedEvent(path)
			}
		}
		if err != nil {
			blocked = key
			if first == nil {
				first = err
			}
		}
	}
	return first
}

func (j eventJournal) read(path string) (ExecutionEvent, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return ExecutionEvent{}, err
	}
	if !st.Mode().IsRegular() || st.Size() > 4<<20+int64(j.aead.Overhead()) {
		return ExecutionEvent{}, ErrProtocolRejected
	}
	if err := securePrivatePath(path, false); err != nil {
		return ExecutionEvent{}, err
	}
	ciphertext, err := os.ReadFile(path)
	if err != nil {
		return ExecutionEvent{}, err
	}
	data, err := j.aead.Open(nil, nil, ciphertext, []byte(path))
	if err != nil {
		return ExecutionEvent{}, ErrProtocolRejected
	}
	defer credential.Zero(data)
	var e ExecutionEvent
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if decoder.Decode(&e) != nil || !validExecutionEvent(e) || j.path(e) != path {
		return ExecutionEvent{}, ErrProtocolRejected
	}
	return e, nil
}
