package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	encconfig "github.com/containers/ocicrypt/config"
	"github.com/moby/sys/reexec"
	"go.podman.io/image/v5/types"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/cri-o/cri-o/internal/storage/native"
)

const (
	nativePullWorker   = "crio-native-pull-image"
	nativePullParentFD = 3
)

//nolint:gochecknoinits // The daemon dispatches child commands through reexec.Init.
func init() {
	reexec.Register(nativePullWorker, runNativePullWorker)
}

// Native pull workers receive only the content selected by the daemon and
// the credentials and TLS settings for the approved endpoint.
type nativePullRequest struct {
	Logical          string                   `json:"logical"`
	Physical         string                   `json:"physical"`
	Stage            string                   `json:"stage"`
	ParentCgroup     string                   `json:"parentCgroup"`
	ProgressInterval time.Duration            `json:"progressInterval"`
	ParallelLayers   int                      `json:"parallelLayers"`
	Decryption       *encconfig.DecryptConfig `json:"decryption"`
	Credentials      auth.Credential          `json:"credentials"`
	DockerCertPath   string                   `json:"dockerCertPath"`
	DockerCertDir    string                   `json:"dockerCertDir"`
	PlainHTTP        bool                     `json:"plainHTTP"`
	Insecure         bool                     `json:"insecure"`
	Work             *native.PullWork         `json:"work"`
}

type nativePullOutput struct {
	Progress       *types.ProgressProperties `json:",omitempty"`
	Error          string                    `json:",omitempty"`
	Done           bool                      `json:",omitempty"`
	Unavailable    bool                      `json:",omitempty"`
	SchemeMismatch bool                      `json:",omitempty"`
}

func runNativePullTransfer(
	ctx context.Context,
	request *nativePullRequest,
	progress chan<- types.ProgressProperties,
) error {
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}

	// Credentials and decryption keys travel only over stdin.
	command := exec.CommandContext(ctx, reexec.Self())
	command.Args = []string{nativePullWorker}
	command.Stdin = bytes.NewReader(data)

	// Linux parent-death signals follow the thread that forked the worker.
	// A pipe follows the lifetime of the daemon even when that thread exits.
	parentRead, parentWrite, err := os.Pipe()
	if err != nil {
		return err
	}

	defer parentRead.Close()
	defer parentWrite.Close()

	command.ExtraFiles = []*os.File{parentRead}

	var stderr bytes.Buffer

	command.Stderr = &stderr

	output, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	defer output.Close()

	if err := command.Start(); err != nil {
		return err
	}

	done, readErr := readNativePullOutput(ctx, output, progress)
	if readErr != nil {
		if err := command.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			readErr = errors.Join(readErr, fmt.Errorf("stop native pull worker: %w", err))
		}
	}

	waitErr := command.Wait()

	if err := ctx.Err(); err != nil {
		return err
	}

	if readErr != nil {
		return readErr
	}

	if waitErr != nil {
		return fmt.Errorf(
			"native pull worker failed: %w: %s",
			waitErr,
			strings.TrimSpace(stderr.String()),
		)
	}

	if !done {
		return errors.New("native pull worker did not report completion")
	}

	return nil
}

func readNativePullOutput(
	ctx context.Context,
	input io.Reader,
	progress chan<- types.ProgressProperties,
) (bool, error) {
	decoder := json.NewDecoder(input)
	done := false

	for {
		var event nativePullOutput

		err := decoder.Decode(&event)
		if errors.Is(err, io.EOF) {
			return done, nil
		}

		if err != nil {
			return false, fmt.Errorf("read native pull worker response: %w", err)
		}

		if event.Error != "" {
			failure := errors.New(event.Error)
			if event.Unavailable {
				failure = fmt.Errorf("%w: %w", syscall.ECONNREFUSED, failure)
			}

			if event.SchemeMismatch {
				failure = fmt.Errorf("%w: %w", http.ErrSchemeMismatch, failure)
			}

			return false, failure
		}

		done = done || event.Done
		if event.Progress != nil && progress != nil {
			select {
			case progress <- *event.Progress:
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
	}
}

func runNativePullWorker() {
	parent := os.NewFile(nativePullParentFD, "native-pull-daemon")

	// Daemon exit must interrupt even the initial systemd scope job.
	go func() {
		var data [1]byte
		if _, err := parent.Read(data[:]); !errors.Is(err, os.ErrClosed) {
			os.Exit(1)
		}
	}()

	encoder := json.NewEncoder(os.Stdout)
	err := nativePullWorkerMain(encoder)
	_ = parent.Close()

	if err != nil {
		if sendErr := encoder.Encode(nativePullOutput{
			Error:          err.Error(),
			Unavailable:    errors.Is(err, syscall.ECONNREFUSED),
			SchemeMismatch: errors.Is(err, http.ErrSchemeMismatch),
		}); sendErr != nil {
			fmt.Fprintln(os.Stderr, "unable to report native pull result")
		}

		os.Exit(1)
	}
}

func nativePullWorkerMain(output *json.Encoder) error {
	var request nativePullRequest
	if err := json.NewDecoder(os.Stdin).Decode(&request); err != nil {
		return err
	}

	if request.Work == nil {
		return errors.New("native pull worker was given no content to transfer")
	}

	if err := moveSelfToCgroup(request.ParentCgroup); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logical, err := nativeRegistryReference(request.Logical)
	if err != nil {
		return err
	}

	physical, err := nativeRegistryReference(request.Physical)
	if err != nil {
		return err
	}

	var pool nativeRegistryClientPool

	defer pool.close()

	client, err := pool.client(logical, physical, &types.SystemContext{
		DockerCertPath:           request.DockerCertPath,
		DockerPerHostCertDirPath: request.DockerCertDir,
	}, request.Insecure)
	if err != nil {
		return err
	}

	progress := make(chan types.ProgressProperties)
	progressResult := make(chan error, 1)

	go func() {
		for item := range progress {
			if err := output.Encode(nativePullOutput{Progress: &item}); err != nil {
				cancel()

				progressResult <- err

				return
			}
		}

		progressResult <- nil
	}()

	transferErr := native.TransferPullWork(
		ctx,
		request.Stage,
		request.Physical,
		request.Work,
		&native.PullOptions{
			Client:           client.client,
			TokenClient:      client.tokenClient,
			Credentials:      request.Credentials,
			Decryption:       request.Decryption,
			PlainHTTP:        request.PlainHTTP,
			Progress:         nativeProgressReporter(ctx, progress),
			ProgressInterval: request.ProgressInterval,
			ParallelLayers:   request.ParallelLayers,
		},
	)
	close(progress)

	if err := errors.Join(transferErr, <-progressResult); err != nil {
		return err
	}

	return output.Encode(nativePullOutput{Done: true})
}
