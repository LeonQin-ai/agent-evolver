package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

// A per-user key is provisioned only by the explicit Start menu action.
// The desktop and its tools never inherit release or evidence credentials.
type dataBlob struct {
	Size uint32
	Data *byte
}

func protectKey(in []byte, encrypt bool) ([]byte, error) {
	if len(in) == 0 || len(in) > 4096 {
		return nil, errors.New("invalid local signing material")
	}
	name := "CryptUnprotectData"
	if encrypt {
		name = "CryptProtectData"
	}
	proc := syscall.NewLazyDLL("crypt32.dll").NewProc(name)
	src := dataBlob{uint32(len(in)), &in[0]}
	var dest dataBlob
	ok, _, e := proc.Call(uintptr(unsafe.Pointer(&src)), 0, 0, 0, 0, 1, uintptr(unsafe.Pointer(&dest)))
	if ok == 0 {
		return nil, e
	}
	defer syscall.LocalFree(syscall.Handle(unsafe.Pointer(dest.Data)))
	return bytes.Clone(unsafe.Slice(dest.Data, dest.Size)), nil
}

var errRetryHistory = errors.New("已有发布或回退记录，保留原有操作员决策")

type localRetry struct {
	operator, evidence string
	pending            []byte
}

func prepareRetry(data string, enable bool, env []string) ([]string, *localRetry, error) {
	path := filepath.Join(data, "retry-signing-key.dpapi")
	stored, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && !enable {
		return env, nil, nil
	}
	for _, name := range []string{"EVOLVER_RELEASE_SEED", "EVOLVER_AUTO_LOCAL_RETRY", "EVOLVER_RELEASE_TOKEN", "EVOLVER_EVIDENCE_TOKEN"} {
		if _, external := os.LookupEnv(name); external {
			if enable {
				return nil, nil, errors.New("已启用外部发布配置，无法覆盖。")
			}
			return env, nil, nil
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		key := make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return nil, nil, err
		}
		stored, err = protectKey(key, true)
		if err != nil {
			return nil, nil, err
		}
		f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return nil, nil, e
		}
		_, err = f.Write(stored)
		if e = f.Close(); err == nil {
			err = e
		}
	}
	if err != nil {
		return nil, nil, err
	}
	seed, err := protectKey(stored, false)
	if err != nil || len(seed) != 32 {
		return nil, nil, errors.New("无法读取当前 Windows 用户的重试签名密钥")
	}
	r := &localRetry{operator: rand.Text() + rand.Text(), evidence: rand.Text() + rand.Text()}
	return append(env, "EVOLVER_AUTO_LOCAL_RETRY=1", "EVOLVER_RELEASE_SEED="+base64.StdEncoding.EncodeToString(seed), "EVOLVER_RELEASE_TOKEN="+r.operator, "EVOLVER_EVIDENCE_TOKEN="+r.evidence), r, nil
}

// Two handles on a disposable file. The reader remains open at the same
// offset across ERROR_LOCK_VIOLATION and exactly one retry.
func measurePair(dir string) error {
	writer, err := os.CreateTemp(dir, "read-probe-*")
	if err != nil {
		return err
	}
	defer os.Remove(writer.Name())
	defer writer.Close()
	payload := []byte(rand.Text())
	if _, err = writer.Write(payload); err != nil {
		return err
	}
	reader, err := os.Open(writer.Name())
	if err != nil {
		return err
	}
	defer reader.Close()
	kernel := syscall.NewLazyDLL("kernel32.dll")
	lock := func(method string) error {
		ok, _, e := kernel.NewProc(method).Call(writer.Fd(), 0, 0, uintptr(len(payload)), 0)
		if ok == 0 {
			return e
		}
		return nil
	}
	if err = lock("LockFile"); err != nil {
		return err
	}
	buf := make([]byte, len(payload))
	if n, e := reader.Read(buf); n != 0 || !errors.Is(e, syscall.Errno(33)) {
		return errors.New("未观测到预期的 Windows 文件锁冲突")
	}
	if err = lock("UnlockFile"); err != nil {
		return err
	}
	if n, e := reader.Read(buf); e != nil || n != len(buf) || !bytes.Equal(buf, payload) {
		return errors.New("文件锁解除后重读校验失败")
	}
	return nil
}

func (r *localRetry) verify(ctx context.Context, origin, dir string) error {
	client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	call := func(path, token string, body, out any) error {
		method := "GET"
		if body != nil {
			method = "POST"
		}
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, origin+path, nil)
		if err != nil {
			return err
		}
		if body != nil {
			req.Body = io.NopCloser(bytes.NewReader(data))
			req.ContentLength = int64(len(data))
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if path == "/v1/runs" {
			req.Header.Set("Idempotency-Key", "windows-probe-"+rand.Text())
		}
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode/100 != 2 {
			return fmt.Errorf("%s HTTP %d", path, res.StatusCode)
		}
		if out != nil {
			return json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(out)
		}
		return nil
	}
	var events []json.RawMessage
	if err := call("/v1/releases/events", r.operator, nil, &events); err != nil {
		return err
	}
	if len(events) != 0 {
		return errRetryHistory
	}
	if err := r.persist(dir); err != nil {
		return err
	}
	var ids []string
	for i := 0; i < 36; i++ {
		if err := measurePair(dir); err != nil {
			return err
		}
		ids = append(ids, "windows-lock-"+rand.Text())
	}
	for _, id := range ids {
		body := map[string]any{"id": id, "category": "tool", "operation": "file_read_retry", "succeeded": false, "retry_succeeded": true}
		if err := call("/v1/evidence/traces", r.evidence, body, nil); err != nil {
			return err
		}
	}
	var run struct{ ID int64 }
	if err := call("/v1/runs", "", struct{}{}, &run); err != nil {
		return err
	}
	path := fmt.Sprintf("/v1/runs/%d", run.ID)
	for {
		var state struct {
			Completed any `json:"completed_at"`
			Failed    any `json:"failed_at"`
			Cancelled any `json:"cancelled_at"`
		}
		if err := call(path, "", nil, &state); err != nil {
			return err
		}
		if state.Completed != nil {
			break
		}
		if state.Failed != nil || state.Cancelled != nil {
			return errors.New("重试资格评估未通过")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(350 * time.Millisecond):
		}
	}
	var release struct {
		ID       string
		Manifest struct {
			Evaluation struct {
				Category            string
				Observed, Recovered int
			}
		}
	}
	if err := call(path+"/release", r.operator, map[string]bool{"confirm": true}, &release); err != nil {
		return err
	}
	ev := release.Manifest.Evaluation
	if _, e := hex.DecodeString(release.ID); e != nil || len(release.ID) != 64 || ev.Category != "tool" || ev.Observed < 4 || ev.Recovered != ev.Observed {
		return errors.New("未通过独立保留样本门槛")
	}
	return call("/v1/releases/activate", r.operator, map[string]string{"expected": "", "target": release.ID}, nil)
}
