package localrunner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"time"

	"github.com/belevtsev/kitsu/v3/internal/proc"
)

const notifyTimeout = 10 * time.Second

// Notify sends a best-effort desktop notification on macOS (osascript) or
// Linux (notify-send). Missing notification tools are ignored cleanly.
func Notify(ctx context.Context, title, message string) error {
	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("osascript"); err != nil {
			return nil
		}
		script := fmt.Sprintf("display notification %s with title %s", strconv.Quote(message), strconv.Quote(title))
		res := proc.Run(ctx, proc.Spec{
			Path: "osascript", Args: []string{"-e", script},
			Env: os.Environ(), Timeout: notifyTimeout, StdoutLimit: 1024, StderrLimit: 1024,
		})
		if res.Code != 0 {
			return fmt.Errorf("osascript exit %d", res.Code)
		}
		return nil
	case "linux":
		if _, err := exec.LookPath("notify-send"); err != nil {
			return nil
		}
		res := proc.Run(ctx, proc.Spec{
			Path: "notify-send", Args: []string{title, message},
			Env: os.Environ(), Timeout: notifyTimeout, StdoutLimit: 1024, StderrLimit: 1024,
		})
		if res.Code != 0 {
			return fmt.Errorf("notify-send exit %d", res.Code)
		}
		return nil
	default:
		return nil
	}
}

// RunDoneHook executes an argv completion hook without a shell, supplying
// extra KITSU_TASK_* environment variables and bounding execution to 30s.
func RunDoneHook(ctx context.Context, dir string, argv, extraEnv []string) error {
	if len(argv) == 0 {
		return nil
	}
	res := proc.Run(ctx, proc.Spec{
		Path: argv[0], Args: argv[1:], Dir: dir,
		Env: append(os.Environ(), extraEnv...), Timeout: 30 * time.Second,
		StdoutLimit: 4 << 10, StderrLimit: 4 << 10,
	})
	if res.Err != nil {
		return res.Err
	}
	if res.Code != 0 {
		return fmt.Errorf("%s exited with status %d", argv[0], res.Code)
	}
	return nil
}
