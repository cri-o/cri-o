package native

import (
	"os"
	"strconv"
	"testing"

	"github.com/prometheus/procfs"
	"github.com/stretchr/testify/require"
)

func TestStoppedWorkloadWithSharedMonitor(t *testing.T) {
	t.Parallel()

	proc, err := procfs.NewProc(os.Getpid())
	require.NoError(t, err)

	stat, err := proc.Stat()
	require.NoError(t, err)

	active := containerProcess{Pid: os.Getpid(), StartTime: strconv.FormatUint(stat.Starttime, 10)}
	exited := containerProcess{Pid: active.Pid, StartTime: "0"}

	for _, tt := range []struct {
		name        string
		init        containerProcess
		shared      containerProcess
		wantStopped bool
	}{
		{name: "confirmed shared monitor", init: exited, shared: active, wantStopped: true},
		{name: "monitor PID was reused", init: exited, shared: exited},
		{name: "shared monitor start time unknown", init: exited, shared: containerProcess{Pid: active.Pid}},
		{name: "init is still active", init: active, shared: active},
		{name: "old state without init identity", shared: active},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root, err := os.OpenRoot(t.TempDir())
			require.NoError(t, err)

			defer root.Close()

			state := containerProcessState{
				InitPid:          tt.init.Pid,
				InitStartTime:    tt.init.StartTime,
				ContainerMonitor: active,
			}
			require.NoError(t, writeJSON(root, "state.json", &state))

			err = checkContainerProcessFiles(root, ".", nil, ".", tt.shared)
			if tt.wantStopped {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "is still active")
			}
		})
	}
}
