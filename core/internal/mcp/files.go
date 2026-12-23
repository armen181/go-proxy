package mcp

import (
	"context"
	"fmt"

	"github.com/goproxy/goproxy-core/internal/machines"
)

// The file tools. A key can do the same with run_command; here the client has
// no quoting to get wrong, and a file is never left half written.

const defaultReadBytes = 32 << 10

type readFileArgs struct {
	PC     string `json:"pc"`
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
	Limit  *int   `json:"limit"`
}

func (h *Handler) readFile(ctx context.Context, t *toolCall) toolResult {
	var a readFileArgs
	if err := decodeArgs(t.args, &a); err != nil {
		return toolError(err.Error())
	}
	t.about(a.PC, a.Path)
	limit := defaultReadBytes
	if a.Limit != nil {
		limit = *a.Limit
	}
	switch {
	case a.PC == "" || a.Path == "":
		return toolError("pc and path are required")
	case a.Offset < 0:
		return toolError("offset must be 0 or more")
	case limit < 1 || limit > machines.MaxFileRead:
		return toolError(fmt.Sprintf("limit must be between 1 and %d", machines.MaxFileRead))
	}
	return h.withPC(ctx, t, a.PC, func(ctx context.Context, id string, by machines.Actor) (toolResult, error) {
		f, err := h.d.Machines.ReadFile(ctx, id, by, a.Path, a.Offset, limit)
		if err != nil {
			return toolResult{}, err
		}
		n := f.Next - f.Start
		t.entry.Result = fmt.Sprintf("%d of %d bytes read", n, f.Size)
		h.d.Log("mcp: read_file key=%s pc=%s bytes=%d", by.ID, id, n)
		head := fmt.Sprintf("Bytes %d to %d of %d", f.Start, f.Next, f.Size)
		if f.Next < f.Size {
			head += fmt.Sprintf(". There is more: call again with offset %d.", f.Next)
		} else {
			head += ", the end of the file."
		}
		if f.NotUTF8 {
			head += " Some bytes are not UTF-8 text and are shown as �: do not write this text back."
		}
		return textResult(head+"\n\n"+f.Text, map[string]any{
			"content": f.Text, "offset": f.Start, "nextOffset": f.Next, "size": f.Size, "notUtf8": f.NotUTF8,
		}), nil
	})
}

type writeFileArgs struct {
	PC            string  `json:"pc"`
	Path          string  `json:"path"`
	Content       *string `json:"content"`
	Append        bool    `json:"append"`
	CreateFolders bool    `json:"create_folders"`
}

func (h *Handler) writeFile(ctx context.Context, t *toolCall) toolResult {
	var a writeFileArgs
	if err := decodeArgs(t.args, &a); err != nil {
		return toolError(err.Error())
	}
	t.about(a.PC, a.Path)
	if a.PC == "" || a.Path == "" || a.Content == nil {
		return toolError("pc, path and content are required")
	}
	return h.withPC(ctx, t, a.PC, func(ctx context.Context, id string, by machines.Actor) (toolResult, error) {
		size, err := h.d.Machines.WriteFile(ctx, id, by, a.Path, []byte(*a.Content), a.Append, a.CreateFolders)
		if err != nil {
			return toolResult{}, err
		}
		n := len(*a.Content)
		t.entry.Result = fmt.Sprintf("%d bytes written", n)
		if a.Append {
			t.entry.Result = fmt.Sprintf("%d bytes added", n)
		}
		h.d.Log("mcp: write_file key=%s pc=%s bytes=%d", by.ID, id, n)
		return textResult(fmt.Sprintf("%s. The file has %d bytes now.", t.entry.Result, size),
			map[string]any{"written": n, "size": size}), nil
	})
}

// fileTools describes the file tools for tools/list.
func fileTools() []any {
	path := map[string]any{"type": "string", "description": "The file. A relative path, or one that starts with ~/, is in the user's home folder. No other shell syntax."}
	return []any{
		map[string]any{
			"name": "read_file",
			"description": "Read a text file on a Remote PC, 32 KB per call unless limit says otherwise. For a larger file go on with the next offset, " +
				"or find the place with run_command (grep) first. A binary file is refused.",
			"inputSchema": objectSchema(map[string]any{
				"pc":     pcArg,
				"path":   path,
				"offset": map[string]any{"type": "integer", "minimum": 0, "default": 0, "description": "Start at this byte."},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": machines.MaxFileRead, "default": defaultReadBytes, "description": "Read at most this many bytes."},
			}, []string{"pc", "path"}),
			"annotations": map[string]any{"readOnlyHint": true},
		},
		map[string]any{
			"name": "write_file",
			"description": "Write a text file on a Remote PC: the whole file, or with append its end. An existing file is replaced in one step and keeps its mode. " +
				"At most 256 KB per call; write a longer file in parts with append.",
			"inputSchema": objectSchema(map[string]any{
				"pc":             pcArg,
				"path":           path,
				"content":        map[string]any{"type": "string", "description": "The text, exactly as it should be in the file."},
				"append":         map[string]any{"type": "boolean", "default": false, "description": "Add the content to the end of the file."},
				"create_folders": map[string]any{"type": "boolean", "default": false, "description": "Make missing folders of the path."},
			}, []string{"pc", "path", "content"}),
			"annotations": map[string]any{"destructiveHint": true},
		},
	}
}
