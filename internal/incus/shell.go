package incus

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"syscall"

	"github.com/coder/websocket"

	"github.com/tbrockman/rig/internal/tty"
)

// Shell runs an interactive login shell in the guest, with a TTY.
func (c *Client) Shell(name string) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rows, cols := tty.Size(os.Stdout)
	body := map[string]any{
		"command":            []string{"bash", "-l"},
		"wait-for-websocket": true,
		"interactive":        true,
		"width":              cols,
		"height":             rows,
	}
	env, _, err := c.call("POST", "/1.0/instances/"+url.PathEscape(name)+"/exec", body, "")
	if err != nil {
		return err
	}
	var fds execFDs
	if err := json.Unmarshal(env.Metadata, &fds); err != nil {
		return fmt.Errorf("shell: cannot read fd secrets: %w", err)
	}

	// Interactive mode multiplexes stdio onto one socket; "control" carries
	// window resizes.
	conn, err := c.dialOperation(ctx, env.Operation, fds.Metadata.FDs["0"])
	if err != nil {
		return err
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	var control *websocket.Conn
	if secret, ok := fds.Metadata.FDs["control"]; ok {
		if control, err = c.dialOperation(ctx, env.Operation, secret); err == nil {
			defer control.Close(websocket.StatusNormalClosure, "")
			winch := make(chan os.Signal, 1)
			signal.Notify(winch, syscall.SIGWINCH)
			defer signal.Stop(winch)
			go func() {
				for range winch {
					r, c2 := tty.Size(os.Stdout)
					msg, _ := json.Marshal(map[string]any{
						"command": "window-resize",
						"args":    map[string]string{"width": fmt.Sprint(c2), "height": fmt.Sprint(r)},
					})
					_ = control.Write(ctx, websocket.MessageText, msg)
				}
			}()
		}
	}

	if restore, err := tty.MakeRaw(os.Stdin); err == nil {
		defer restore()
	}

	go func() {
		_, _ = io.Copy(wsWriter{ctx, conn}, os.Stdin)
		conn.Close(websocket.StatusNormalClosure, "")
	}()
	pump(ctx, conn, os.Stdout)

	code, err := c.waitExec(env.Operation, 0)
	if err != nil {
		return err
	}
	if code != 0 {
		return &ExitError{Code: code}
	}
	return nil
}
