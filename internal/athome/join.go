package athome

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"

	"github.com/ns-consult/flyerbase/internal/repos"
)

//go:embed GUIDE.md
var guide []byte

// Join makes a folder for a tool: the app's newest files, and how to reach the console at
// address. toolKey is the console's ToolKey.
func Join(ctx context.Context, store *repos.Store, project, tool, address, toolKey, dir string) error {
	if !toolName.MatchString(tool) {
		return fmt.Errorf("%q: a tool's name has small letters, digits and -, such as claude-code", tool)
	}
	commit, files, err := store.Files(ctx, project)
	if err != nil {
		return err
	}
	if commit == "" {
		return errors.New("the app has no code here")
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	write := func(name string, b []byte, mode fs.FileMode) {
		if err == nil {
			err = errors.Join(root.MkdirAll(path.Dir(name), 0o755), root.WriteFile(name, b, mode))
		}
	}
	for name, b := range files {
		write(name, b, 0o644)
	}
	key := tool + "." + toolKey
	mcp := func(server map[string]any) []byte {
		server["headers"] = map[string]string{"Authorization": "Bearer " + key}
		b, _ := json.MarshalIndent(map[string]any{"mcpServers": map[string]any{"flyerbase": server}}, "", "  ")
		return append(b, '\n')
	}
	write(".flyerbase/key", []byte(key+"\n"), 0o600)
	write(".flyerbase/url", []byte(address+"\n"), 0o600)
	write(".flyerbase/base", []byte(commit+"\n"), 0o600)
	write(".mcp.json", mcp(map[string]any{"type": "http", "url": address + "/mcp"}), 0o600)     // Claude Code
	write(".cursor/mcp.json", mcp(map[string]any{"url": address + "/mcp"}), 0o600)              // Cursor
	write(".agents/mcp_config.json", mcp(map[string]any{"serverUrl": address + "/mcp"}), 0o600) // Antigravity
	write(".gitignore", []byte(".flyerbase/\n.mcp.json\n.cursor/mcp.json\n.agents/mcp_config.json\n"), 0o644)
	write("GUIDE.md", guide, 0o644)
	return err
}
