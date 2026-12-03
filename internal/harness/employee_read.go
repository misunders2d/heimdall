package harness

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

// EmployeeReadMCP is Codex's confined text reader when native shell tools are
// off. The host binary runs it with the same non-root UID as the harness.
func EmployeeReadMCP(in io.Reader, out io.Writer) error {
	if os.Geteuid() == 0 || os.Getenv("PI_RESTRICTED_EXTERNAL_USER") != "1" {
		return errors.New("employee reader requires the restricted employee account")
	}
	return serveEmployeeRead(in, out, os.Getenv("HEIMDALL_TURN_DIR"), SharedRoot)
}

func serveEmployeeRead(in io.Reader, out io.Writer, turn, shared string) error {
	scan := bufio.NewScanner(in)
	enc := json.NewEncoder(out)
	for scan.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string `json:"name"`
				Arguments struct {
					Path string `json:"path"`
				} `json:"arguments"`
			} `json:"params"`
		}
		if json.Unmarshal(scan.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "initialize":
			resp["result"] = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "heimdall-files", "version": "1"}}
		case "ping":
			resp["result"] = map[string]any{}
		case "tools/list":
			resp["result"] = map[string]any{"tools": []json.RawMessage{
				json.RawMessage(`{"name":"read","description":"Read shared instructions, skills and current-turn text files. Use an absolute shared path or a path relative to the turn directory.","inputSchema":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false},"annotations":{"readOnlyHint":true}}`),
			}}
		case "tools/call":
			text, ok := "", false
			if req.Params.Name == "read" {
				text, ok = employeeTextFile(req.Params.Arguments.Path, turn, shared)
			}
			if !ok {
				text = "Cannot read this path. Use a shared skill or current-turn text file under 256 KiB."
			}
			resp["result"] = map[string]any{"content": []any{map[string]string{"type": "text", "text": text}}, "isError": !ok}
		default:
			resp["error"] = map[string]any{"code": -32601, "message": "Method not found"}
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scan.Err()
}

func employeeTextFile(path, turn, shared string) (string, bool) {
	if path == "" {
		return "", false
	}
	root := turn
	if filepath.IsAbs(path) {
		switch {
		case filepath.Clean(path) == filepath.Join(shared, "AGENTS.md"):
			root = shared
		case strings.HasPrefix(filepath.Clean(path), filepath.Join(shared, "skills")+string(filepath.Separator)):
			root = filepath.Join(shared, "skills")
		}
		var err error
		path, err = filepath.Rel(root, path)
		if err != nil {
			return "", false
		}
	}
	if !filepath.IsAbs(root) || !filepath.IsLocal(path) || path == "." {
		return "", false
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return "", false
	}
	defer dir.Close()
	f, err := dir.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	const max = 256 << 10
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	return string(data), err == nil && len(data) <= max && utf8.Valid(data)
}
