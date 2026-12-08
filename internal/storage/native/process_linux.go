package native

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"github.com/prometheus/procfs"
)

// CheckContainerStopped verifies that recorded processes are gone before startup cleanup.
func (s *Store) CheckContainerStopped(id string) error {
	return s.checkContainerStopped(id, containerProcess{})
}

// CheckWorkloadStopped ignores an exactly identified shared sandbox monitor.
func (s *Store) CheckWorkloadStopped(id string, monitorPID int, monitorStartTime string) error {
	return s.checkContainerStopped(id, containerProcess{
		Pid: monitorPID, StartTime: monitorStartTime,
	})
}

func (s *Store) checkContainerStopped(id string, sharedMonitor containerProcess) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if err := validContainerID(id); err != nil {
		return err
	}

	path := filepath.Join(containersDirectory, id)

	return checkContainerProcessFiles(s.state.root, path, s.run, path, sharedMonitor)
}

// CheckContainerStoppedAt checks runtime state in the legacy work and bundle directories.
func CheckContainerStoppedAt(workDir, runDir string) error {
	state, err := os.OpenRoot(workDir)
	if err != nil {
		return err
	}
	defer state.Close()

	run, err := os.OpenRoot(runDir)
	if err != nil {
		return err
	}
	defer run.Close()

	return checkContainerProcessFiles(state, ".", run, ".", containerProcess{})
}

type containerProcess struct {
	Pid       int    `json:"pid"`
	StartTime string `json:"startTime"`
}

type containerProcessState struct {
	Pid              int              `json:"pid"`
	InitPid          int              `json:"initPid"`
	InitStartTime    string           `json:"initStartTime"`
	ContainerMonitor containerProcess `json:"containerMonitorProcess"`
}

func checkContainerStopped(id string, stateRoot, runRoot *os.Root) error {
	path := filepath.Join(containersDirectory, id)

	return checkContainerProcessFiles(stateRoot, path, runRoot, path, containerProcess{})
}

func checkContainerProcessFiles(
	stateRoot *os.Root,
	stateDir string,
	runRoot *os.Root,
	runDir string,
	sharedMonitor containerProcess,
) error {
	var state containerProcessState
	if err := readJSON(stateRoot, filepath.Join(stateDir, "state.json"), &state); err != nil &&
		!errors.Is(err, fs.ErrNotExist) {
		return err
	}

	init := containerProcess{Pid: state.InitPid, StartTime: state.InitStartTime}
	if init.Pid == 0 {
		init.Pid = state.Pid
	}

	processes := []containerProcess{init, state.ContainerMonitor}

	if runRoot != nil {
		// The runtime can write these before CRI-O commits state.json.
		for i, file := range []string{"pidfile", "conmon-pidfile"} {
			var pid int
			if err := readJSON(runRoot, filepath.Join(runDir, file), &pid); err != nil &&
				!errors.Is(err, fs.ErrNotExist) {
				return err
			}

			if pid > 0 && pid != processes[i].Pid {
				processes = append(processes, containerProcess{Pid: pid})
			}
		}
	}

	for i, process := range processes {
		// Incomplete older state still requires waiting for the recorded
		// monitor. The init must have its own persisted process identity.
		if i == 1 && state.InitPid > 0 && state.InitStartTime != "" &&
			sharedMonitor.Pid > 0 && sharedMonitor.StartTime != "" && process == sharedMonitor {
			continue
		}

		if err := process.checkStopped(); err != nil {
			return err
		}
	}

	return nil
}

func (p containerProcess) checkStopped() error {
	if p.Pid < 1 {
		return nil
	}

	proc, err := procfs.NewProc(p.Pid)
	if err == nil {
		var stat procfs.ProcStat

		stat, err = proc.Stat()
		if err == nil {
			if stat.State == "Z" ||
				(p.StartTime != "" && p.StartTime != strconv.FormatUint(stat.Starttime, 10)) {
				return nil
			}

			return fmt.Errorf("process %d is still active", p.Pid)
		}
	}

	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return fmt.Errorf("check process %d: %w", p.Pid, err)
}
