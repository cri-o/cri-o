package config_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.podman.io/storage"

	"github.com/cri-o/cri-o/internal/config/cgmgr"
	v2 "github.com/cri-o/cri-o/pkg/annotations/v2"
	"github.com/cri-o/cri-o/pkg/config"
	"github.com/cri-o/cri-o/utils/cmdrunner"
)

const (
	alwaysPresentPath = "/tmp"
	invalid           = "invalid"

	// conmonrsV120 is the command of a fake conmon-rs v1.2.0, which supports
	// streaming over websockets and port forwarding.
	conmonrsV120 = `echo '{ "version": "1.2.0", "features": ["portforward", "idletimeout", "streamingprotocols"] }'`
)

// The actual test suite.
var _ = t.Describe("Config", func() {
	BeforeEach(beforeEach)

	runtimeValidConfig := func() *config.Config {
		sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
			RuntimePath:        validFilePath,
			RuntimeType:        config.DefaultRuntimeType,
			ContainerMinMemory: "12MiB",
		}
		sut.PinnsPath = validFilePath
		sut.NamespacesDir = os.TempDir()
		sut.Conmon = validConmonPath()
		tmpDir := t.MustTempDir("cni-test")
		sut.PluginDirs = []string{tmpDir}
		sut.NetworkDir = os.TempDir()
		sut.LogDir = "/"
		sut.Listen = t.MustTempFile("crio.sock")
		sut.HooksDir = []string{}

		return sut
	}

	isRootless := func() bool {
		return os.Geteuid() != 0
	}

	t.Describe("ValidateConfig", func() {
		It("should succeed with default config", func() {
			// Given

			// When
			err := sut.Validate(false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with runtime checks", func() {
			if isRootless() {
				Skip("this test does not work rootless")
			}

			// Given
			sut = runtimeValidConfig()

			// When
			err := sut.Validate(true)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		DescribeTable("should default stream_websockets of pod runtimes by stream_enable_tls",
			func(streamEnableTLS, expectWebsockets bool) {
				if isRootless() {
					Skip("this test does not work rootless")
				}

				// Given
				conmonrs := conmonrsFakeBinary(conmonrsV120)
				DeferCleanup(os.RemoveAll, conmonrs)

				sut = runtimeValidConfig()
				sut.Runtimes["pod"] = &config.RuntimeHandler{
					RuntimePath: validFilePath,
					RuntimeType: config.RuntimeTypePod,
					MonitorPath: conmonrs,
				}

				if streamEnableTLS {
					sut.StreamEnableTLS = true
					sut.StreamTLSCert = "cert"
					sut.StreamTLSKey = "key"
				}

				// When
				err := sut.Validate(true)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes).To(HaveKey("pod"))
				Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(Equal(expectWebsockets))
			},
			Entry("enabled without TLS", false, true),
			Entry("disabled with TLS", true, false),
		)

		It("should fail with invalid log_dir", func() {
			// Given
			sut.LogDir = "/dev/null"

			// When
			err := sut.Validate(true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid runtime config", func() {
			// Given
			sut = runtimeValidConfig()
			sut.Listen = "/proc"

			// When
			err := sut.Validate(true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid api config", func() {
			// Given
			sut.AdditionalDevices = []string{invalidPath}

			// When
			err := sut.Validate(true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid network config", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{RuntimePath: validDirPath}
			sut.Conmon = validConmonPath()
			sut.NetworkDir = invalidPath

			// When
			err := sut.Validate(true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on unrecognized image volume type", func() {
			// Given
			sut.ImageVolumes = invalidPath

			// When
			err := sut.Validate(false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on wrong default ulimits", func() {
			// Given
			sut.DefaultUlimits = []string{"invalid=-1:-1"}

			// When
			err := sut.Validate(false)

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("ValidateAPIConfig", func() {
		It("should succeed with negative GRPCMaxSendMsgSize", func() {
			// Given
			sut.GRPCMaxSendMsgSize = -100

			// When
			err := sut.APIConfig.Validate(false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with negative GRPCMaxRecvMsgSize", func() {
			// Given
			sut.GRPCMaxRecvMsgSize = -100

			// When
			err := sut.APIConfig.Validate(false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail on invalid Listen directory", func() {
			// Given
			sut = runtimeValidConfig()
			sut.Listen = "/proc/dir/crio.sock"

			// When
			err := sut.APIConfig.Validate(true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail if socket removal fails", func() {
			// Given
			sut = runtimeValidConfig()
			sut.Listen = "/proc"

			// When
			err := sut.APIConfig.Validate(true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should succeed if stream server TLS enabled", func() {
			// Given
			sut = runtimeValidConfig()
			sut.StreamEnableTLS = true
			sut.StreamTLSCert = "cert"
			sut.StreamTLSKey = "key"
			sut.StreamTLSCA = "ca"

			// When
			err := sut.APIConfig.Validate(false)

			// Then
			Expect(err).NotTo(HaveOccurred())
		})

		DescribeTable("should parse the stream idle timeout",
			func(value string, expected time.Duration) {
				// Given
				sut.StreamIdleTimeout = value

				// When
				err := sut.APIConfig.Validate(false)

				// Then
				Expect(err).NotTo(HaveOccurred())
				Expect(sut.GetStreamIdleTimeout()).To(Equal(expected))
			},
			Entry("unset uses the streaming server default", "", 4*time.Hour),
			Entry("configured", "30m", 30*time.Minute),
			Entry("disabled", "0", time.Duration(0)),
		)

		DescribeTable("should fail on invalid stream idle timeout",
			func(value string) {
				// Given
				sut.StreamIdleTimeout = value

				// When
				err := sut.APIConfig.Validate(false)

				// Then
				Expect(err).To(HaveOccurred())
			},
			Entry("not a duration", invalid),
			Entry("negative", "-1s"),
		)

		It("should use the stream idle timeout default without validation", func() {
			// Given
			// When
			timeout := sut.GetStreamIdleTimeout()

			// Then
			Expect(timeout).To(Equal(4 * time.Hour))
		})

		It("should fail if stream server TLS enabled and cert is empty", func() {
			// Given
			sut = runtimeValidConfig()
			sut.StreamEnableTLS = true
			sut.StreamTLSCert = ""
			sut.StreamTLSKey = "key"
			sut.StreamTLSCA = "ca"

			// When
			err := sut.APIConfig.Validate(false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail if stream server TLS enabled and key is empty", func() {
			// Given
			sut = runtimeValidConfig()
			sut.StreamEnableTLS = true
			sut.StreamTLSCert = "cert"
			sut.StreamTLSKey = ""
			sut.StreamTLSCA = "ca"

			// When
			err := sut.APIConfig.Validate(false)

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("ValidateRuntimeConfig", func() {
		It("should succeed with default config", func() {
			// Given
			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with empty additional_artifact_stores", func() {
			// Given
			sut.AdditionalArtifactStores = []string{}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with valid absolute paths in additional_artifact_stores", func() {
			// Given
			sut.AdditionalArtifactStores = []string{"/mnt/nfs/store1", "/opt/artifacts"}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail with relative path in additional_artifact_stores", func() {
			// Given
			sut.AdditionalArtifactStores = []string{"./relative/path"}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("additional_artifact_stores"))
			Expect(err.Error()).To(ContainSubstring("./relative/path"))
		})

		It(
			"should fail with mix of absolute and relative paths in additional_artifact_stores",
			func() {
				// Given
				sut.AdditionalArtifactStores = []string{"/valid/store", "relative/path"}

				// When
				err := sut.RuntimeConfig.Validate(nil, false)

				// Then
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("relative/path"))
			},
		)

		It("should fail with dot-dot traversal in additional_artifact_stores", func() {
			// Given
			sut.AdditionalArtifactStores = []string{"/var/lib/../../etc"}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("'..'"))
		})

		It(
			"should fail with path containing special characters in additional_artifact_stores",
			func() {
				// Given
				sut.AdditionalArtifactStores = []string{"/var/lib/store@v1"}

				// When
				err := sut.RuntimeConfig.Validate(nil, false)

				// Then
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("must be absolute"))
			},
		)

		It("should fail with consecutive slashes in additional_artifact_stores", func() {
			// Given
			sut.AdditionalArtifactStores = []string{"/var//lib/store"}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("consecutive forward slashes"))
		})

		It("should fail with empty path in additional_artifact_stores", func() {
			// Given
			sut.AdditionalArtifactStores = []string{""}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must not be empty"))
		})

		It(
			"should succeed with double dots within a filename in additional_artifact_stores",
			func() {
				// Given
				sut.AdditionalArtifactStores = []string{"/var/lib/foo..bar"}

				// When
				err := sut.RuntimeConfig.Validate(nil, false)

				// Then
				Expect(err).ToNot(HaveOccurred())
			},
		)

		It("should fail with single dot component in additional_artifact_stores", func() {
			// Given
			sut.AdditionalArtifactStores = []string{"/var/./lib"}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("'.'"))
		})

		It("should fail with trailing slash in additional_artifact_stores", func() {
			// Given
			sut.AdditionalArtifactStores = []string{"/var/lib/store/"}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("trailing slash"))
		})

		It(
			"should succeed with path at exactly 256 characters in additional_artifact_stores",
			func() {
				// Given
				sut.AdditionalArtifactStores = []string{"/" + strings.Repeat("a", 255)}

				// When
				err := sut.RuntimeConfig.Validate(nil, false)

				// Then
				Expect(err).ToNot(HaveOccurred())
			},
		)

		It("should fail with path exceeding 256 characters in additional_artifact_stores", func() {
			// Given
			sut.AdditionalArtifactStores = []string{"/" + strings.Repeat("a", 256)}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must not exceed 256 characters"))
		})

		It("should succeed during runtime", func() {
			// Given
			sut = runtimeValidConfig()

			// When
			err := sut.RuntimeConfig.Validate(sut.SystemContext, true)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with additional devices", func() {
			// Given
			sut = runtimeValidConfig()
			sut.AdditionalDevices = []string{"/dev/null:/dev/null:rw"}

			// When
			err := sut.RuntimeConfig.Validate(sut.SystemContext, true)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with hooks directories", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath: validFilePath,
				RuntimeType: config.DefaultRuntimeType,
			}
			sut.PinnsPath = validFilePath
			sut.NamespacesDir = os.TempDir()
			sut.Conmon = validConmonPath()
			sut.HooksDir = []string{validDirPath, validDirPath, validDirPath}

			// When
			err := sut.RuntimeConfig.Validate(sut.SystemContext, true)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.HooksDir).To(HaveLen(3))
		})

		It("should sort out invalid hooks directories", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{RuntimePath: validFilePath}
			sut.Conmon = validConmonPath()
			sut.PinnsPath = validFilePath
			sut.NamespacesDir = os.TempDir()
			sut.HooksDir = []string{invalidPath, validDirPath, validDirPath}

			// When
			err := sut.RuntimeConfig.Validate(sut.SystemContext, true)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.HooksDir).To(HaveLen(2))
		})

		It("should create non-existent hooks directory", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{RuntimePath: validFilePath}
			sut.Conmon = validConmonPath()
			sut.PinnsPath = validFilePath
			sut.NamespacesDir = os.TempDir()
			sut.HooksDir = []string{filepath.Join(validDirPath, "new")}

			// When
			err := sut.RuntimeConfig.Validate(sut.SystemContext, true)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.HooksDir).To(HaveLen(1))
		})

		It("should fail on invalid conmon path", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{RuntimePath: validFilePath}
			sut.Conmon = invalidPath
			sut.HooksDir = []string{validDirPath}

			// When
			err := sut.RuntimeConfig.Validate(nil, true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on wrong DefaultUlimits", func() {
			// Given
			sut.DefaultUlimits = []string{invalidPath}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It(
			"should inherit default value if invalid runtime container minimum memory limit is set",
			func() {
				// Given
				sut.Runtimes[config.DefaultRuntime].ContainerMinMemory = "123invalid"

				// When
				err := sut.RuntimeConfig.Validate(nil, false)

				// Then
				Expect(err).ToNot(HaveOccurred())
			},
		)

		It("should fail on wrong invalid device specification", func() {
			// Given
			sut.AdditionalDevices = []string{"::::"}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on invalid device", func() {
			// Given
			sut.AdditionalDevices = []string{invalidPath}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on invalid device mode", func() {
			// Given
			sut.AdditionalDevices = []string{"/dev/null:/dev/null:abc"}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on invalid first device", func() {
			// Given
			sut.AdditionalDevices = []string{"wrong:/dev/null:rw"}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on invalid second device", func() {
			// Given
			sut.AdditionalDevices = []string{"/dev/null:wrong:rw"}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on no default runtime", func() {
			// Given
			sut.Runtimes = config.Runtimes{}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on non existing runtime binary", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath: "not-existing",
			}

			// When
			err := sut.RuntimeConfig.Validate(nil, true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail wrong max log size", func() {
			// Given
			sut.LogSizeMax = 1

			// When
			err := sut.Validate(false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should succeed without defaultRuntime set", func() {
			// Given
			sut.DefaultRuntime = ""

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.DefaultRuntime).To(Equal(config.DefaultRuntime))
		})

		It("should succeed without Runtimes and DefaultRuntime set", func() {
			// Given
			sut.DefaultRuntime = ""
			sut.Runtimes = config.Runtimes{}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.DefaultRuntime).To(Equal(config.DefaultRuntime))
		})

		It("should fail on invalid default_sysctls", func() {
			// Given
			sut.DefaultSysctls = []string{invalid}

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
		})
		It("should pass for valid Timezone", func() {
			// Set a valid Timezone
			sut.Timezone = "America/New_York"

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail for invalid Timezone", func() {
			// Set an invalid Timezone
			sut.Timezone = "InvalidTimezone"

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid timezone: InvalidTimezone"))
		})

		It("should pass for 'Local' Timezone", func() {
			// Set Timezone to 'Local'
			sut.Timezone = "Local"

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})
	})
	t.Describe("TranslateMonitorFields", func() {
		It("should fail on invalid conmon cgroup", func() {
			// Given
			handler := &config.RuntimeHandler{}
			sut.ConmonCgroup = "wrong"

			// When
			err := sut.TranslateMonitorFieldsForHandler(handler, true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on invalid conmon cgroup", func() {
			// Given
			handler := &config.RuntimeHandler{}
			sut.ConmonCgroup = invalid

			// When
			err := sut.TranslateMonitorFieldsForHandler(handler, true)

			// Then
			Expect(err).To(HaveOccurred())
		})
		It("should not fail on cgroupfs as cgroup manager and conmon_cgroup as empty", func() {
			handler := &config.RuntimeHandler{}

			// Given
			cgm, _ := cgmgr.SetCgroupManager( //nolint:errcheck // test setup
				"cgroupfs",
			)
			runtimeConfig := *config.DefaultRuntimeConfig(cgm)

			// When
			err := runtimeConfig.TranslateMonitorFieldsForHandler(handler, true)

			// Then
			Expect(handler.MonitorCgroup).To(Equal(""))
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail on invalid InfraCtrCPUSet", func() {
			// Given
			sut.InfraCtrCPUSet = "unparsable"

			// When
			err := sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should inherit from .Conmon even if bogus", func() {
			// Given
			sut.Conmon = invalidPath
			handler := &config.RuntimeHandler{}

			// When
			err := sut.TranslateMonitorFieldsForHandler(handler, true)

			// Then
			Expect(err).To(HaveOccurred())
		})
		It("should inherit from .Conmon", func() {
			// Given
			sut.Conmon = validConmonPath()
			handler := &config.RuntimeHandler{}

			// When
			err := sut.TranslateMonitorFieldsForHandler(handler, true)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(handler.MonitorPath).To(Equal(sut.Conmon))
		})
		It("should inherit from .ConmonEnv", func() {
			// Given
			sut.ConmonEnv = []string{"PATH=/foo/bar/baz"}
			handler := &config.RuntimeHandler{}

			// When
			err := sut.TranslateMonitorFieldsForHandler(handler, false)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(handler.MonitorEnv).To(Equal(sut.ConmonEnv))
		})
		It("should inherit from .ConmonCgroup", func() {
			// Given
			sut.ConmonCgroup = "system.slice"
			handler := &config.RuntimeHandler{}

			// When
			err := sut.TranslateMonitorFieldsForHandler(handler, false)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(handler.MonitorCgroup).To(Equal(sut.ConmonCgroup))
		})

		It("should configure a taskset prefix for cmdrunner for a valid InfraCtrCPUSet", func() {
			executable, err := exec.LookPath("taskset")
			if err != nil {
				Skip("this test relies on 'taskset' being present")
			}

			// Given
			cmdrunner.ResetPrependedCmd()

			sut.InfraCtrCPUSet = "0"

			// When
			err = sut.RuntimeConfig.Validate(nil, false)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(cmdrunner.GetPrependedCmd()).To(Equal(executable))
		})

		It(
			"should not configure a taskset prefix for cmdrunner for an empty InfraCtrCPUSet",
			func() {
				// Given
				cmdrunner.ResetPrependedCmd()

				sut.InfraCtrCPUSet = ""

				// When
				err := sut.RuntimeConfig.Validate(nil, false)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(cmdrunner.GetPrependedCmd()).To(Equal(""))
			},
		)
	})

	t.Describe("ValidateRuntimes", func() {
		It("should succeed with default config", func() {
			// Given
			// When
			err := sut.ValidateRuntimes()

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with empty runtime_type", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath: validFilePath,
			}

			// When
			err := sut.ValidateRuntimes()

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail if default executable not in $PATH", func() {
			// Given
			sut.Runtimes[invalidPath] = &config.RuntimeHandler{RuntimePath: ""}
			sut.DefaultRuntime = invalidPath

			// When
			err := sut.ValidateRuntimes()

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should not fail if non-default executable not in $PATH", func() {
			// Given
			sut.Runtimes[invalidPath] = &config.RuntimeHandler{RuntimePath: ""}
			sut.DefaultRuntime = config.DefaultRuntime

			// When
			err := sut.ValidateRuntimes()

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail with wrong but set runtime_path", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{RuntimePath: invalidPath}

			// When
			err := sut.ValidateRuntimes()

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with wrong runtime_type", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath: validFilePath,
				RuntimeType: "wrong",
			}

			// When
			err := sut.ValidateRuntimes()

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with wrong allowed_annotation", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath:        validFilePath,
				AllowedAnnotations: []string{"wrong"},
			}

			// When
			err := sut.ValidateRuntimes()

			// Then
			Expect(err).To(HaveOccurred())
		})
		It("should have allowed and disallowed annotation", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath:        validFilePath,
				AllowedAnnotations: []string{v2.Devices},
			}

			// When
			err := sut.ValidateRuntimes()

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(
				sut.Runtimes[config.DefaultRuntime].AllowedAnnotations,
			).To(ContainElement(v2.Devices))
			Expect(
				sut.Runtimes[config.DefaultRuntime].DisallowedAnnotations,
			).NotTo(ContainElement(v2.Devices))
		})

		It("should allow no_sync_log for implicit default runtime", func() {
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath: validFilePath,
			}
			sut.Runtimes[config.DefaultRuntime].NoSyncLog = true

			err := sut.Runtimes[config.DefaultRuntime].Validate(config.DefaultRuntime)

			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Runtimes[config.DefaultRuntime].NoSyncLog).To(BeTrue())
		})

		It("should allow no_sync_log for the 'oci' runtime", func() {
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath: validFilePath,
				RuntimeType: "oci",
			}
			sut.Runtimes[config.DefaultRuntime].NoSyncLog = true

			err := sut.Runtimes[config.DefaultRuntime].Validate(config.DefaultRuntime)

			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Runtimes[config.DefaultRuntime].NoSyncLog).To(BeTrue())
		})

		It("should disallow no_sync_log for the 'vm' runtime", func() {
			sut.Runtimes["kata"] = &config.RuntimeHandler{
				RuntimePath: "containerd-shim-kata-qemu-v2", RuntimeType: config.RuntimeTypeVM,
			}
			sut.Runtimes["kata"].NoSyncLog = true

			err := sut.Runtimes["kata"].ValidateNoSyncLog()

			Expect(err).To(HaveOccurred())
			Expect(
				err,
			).To(MatchError("no_sync_log is only allowed with runtime type 'oci', runtime type is 'vm'"))
		})

		It("should disallow stream_websockets for the 'oci' runtime", func() {
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath:      validFilePath,
				RuntimeType:      config.DefaultRuntimeType,
				StreamWebsockets: new(true),
			}

			err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
				config.DefaultRuntime,
			)

			Expect(err).To(HaveOccurred())
			Expect(
				err,
			).To(MatchError(`only the 'runtime_type = "pod"' supports websocket streaming, not "oci" (runtime "crun")`))
		})

		It("should allow 'stream_websockets == false' for the 'oci' runtime", func() {
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath:      validFilePath,
				RuntimeType:      config.DefaultRuntimeType,
				StreamWebsockets: new(false),
			}

			err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
				config.DefaultRuntime,
			)

			Expect(err).NotTo(HaveOccurred())
		})

		It(
			"should support streaming websockets if conmon-rs speaks the streaming protocols",
			func() {
				fileName := conmonrsFakeBinary(conmonrsV120)
				defer os.RemoveAll(fileName)

				sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
					RuntimePath:      validFilePath,
					RuntimeType:      config.RuntimeTypePod,
					StreamWebsockets: new(true),
					MonitorPath:      fileName,
				}

				err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
					config.DefaultRuntime,
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamWebsockets()).To(BeTrue())
				Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamPortForward()).To(BeTrue())
			},
		)

		It("should disable streaming websockets if conmon-rs only speaks v5 WebSocket", func() {
			fileName := conmonrsFakeBinary(
				`echo '{ "version": "1.1.1", "features": ["sdnotify"] }'`,
			)
			defer os.RemoveAll(fileName)

			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath:      validFilePath,
				RuntimeType:      config.RuntimeTypePod,
				StreamWebsockets: new(true),
				MonitorPath:      fileName,
			}

			err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
				config.DefaultRuntime,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamWebsockets()).To(BeFalse())
			Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamPortForward()).To(BeFalse())
		})

		It("should not serve port forwards from conmon-rs without streaming websockets", func() {
			fileName := conmonrsFakeBinary(conmonrsV120)
			defer os.RemoveAll(fileName)

			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath:      validFilePath,
				RuntimeType:      config.RuntimeTypePod,
				StreamWebsockets: new(false),
				MonitorPath:      fileName,
			}

			err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
				config.DefaultRuntime,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamWebsockets()).To(BeFalse())
			Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamPortForward()).To(BeFalse())
		})

		It("should enable streaming websockets by default if conmon-rs supports it", func() {
			fileName := conmonrsFakeBinary(conmonrsV120)
			defer os.RemoveAll(fileName)

			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath: validFilePath,
				RuntimeType: config.RuntimeTypePod,
				MonitorPath: fileName,
			}

			err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
				config.DefaultRuntime,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamWebsockets()).To(BeTrue())
			Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamPortForward()).To(BeTrue())
		})

		It("should not enable streaming websockets by default if conmon-rs is older", func() {
			fileName := conmonrsFakeBinary(
				`echo '{ "version": "1.1.1", "features": ["sdnotify"] }'`,
			)
			defer os.RemoveAll(fileName)

			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath: validFilePath,
				RuntimeType: config.RuntimeTypePod,
				MonitorPath: fileName,
			}

			err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
				config.DefaultRuntime,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamWebsockets()).To(BeFalse())
		})

		It("should not enable streaming websockets by default if conmon-rs is < v0.7.0", func() {
			fileName := conmonrsFakeBinary("echo 'error: unexpected argument' >&2 && exit 1")
			defer os.RemoveAll(fileName)

			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath: validFilePath,
				RuntimeType: config.RuntimeTypePod,
				MonitorPath: fileName,
			}

			err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
				config.DefaultRuntime,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamWebsockets()).To(BeFalse())
		})

		It("should not enable streaming websockets by default for the 'oci' runtime", func() {
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath: validFilePath,
				RuntimeType: config.DefaultRuntimeType,
			}

			err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
				config.DefaultRuntime,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(sut.Runtimes[config.DefaultRuntime].StreamWebsockets).To(BeNil())
		})

		It("should enable streaming websockets by default when validating the runtimes", func() {
			fileName := conmonrsFakeBinary(conmonrsV120)
			defer os.RemoveAll(fileName)

			sut.Runtimes["pod"] = &config.RuntimeHandler{
				RuntimePath: validFilePath,
				RuntimeType: config.RuntimeTypePod,
				MonitorPath: fileName,
			}

			Expect(sut.ValidateRuntimes()).To(Succeed())
			Expect(sut.Runtimes).To(HaveKey("pod"))
			Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeTrue())
			Expect(sut.Runtimes["pod"].RuntimeStreamPortForward()).To(BeTrue())
		})

		Context("with conmon-rs v1.2.0", func() {
			var conmonrs string

			BeforeEach(func() {
				conmonrs = conmonrsFakeBinary(conmonrsV120)
				DeferCleanup(os.RemoveAll, conmonrs)
			})

			Context("with stream_enable_tls", func() {
				BeforeEach(func() {
					sut.SetStreamEnableTLS(true)
				})

				It("should not enable streaming websockets by default", func() {
					sut.Runtimes["pod"] = &config.RuntimeHandler{
						RuntimePath: validFilePath,
						RuntimeType: config.RuntimeTypePod,
						MonitorPath: conmonrs,
					}

					Expect(sut.ValidateRuntimes()).To(Succeed())
					Expect(sut.Runtimes).To(HaveKey("pod"))
					Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeFalse())
					Expect(sut.Runtimes["pod"].RuntimeStreamPortForward()).To(BeFalse())
				})

				It("should keep streaming websockets if enabled explicitly", func() {
					sut.Runtimes["pod"] = &config.RuntimeHandler{
						RuntimePath:      validFilePath,
						RuntimeType:      config.RuntimeTypePod,
						StreamWebsockets: new(true),
						MonitorPath:      conmonrs,
					}

					Expect(sut.ValidateRuntimes()).To(Succeed())
					Expect(sut.Runtimes).To(HaveKey("pod"))
					Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeTrue())
					Expect(sut.Runtimes["pod"].RuntimeStreamPortForward()).To(BeTrue())
				})
			})

			Context("with exec_cpu_affinity", func() {
				It("should not enable streaming websockets by default", func() {
					sut.Runtimes["pod"] = &config.RuntimeHandler{
						RuntimePath:     validFilePath,
						RuntimeType:     config.RuntimeTypePod,
						MonitorPath:     conmonrs,
						ExecCPUAffinity: config.ExecCPUAffinityTypeFirst,
					}

					Expect(sut.ValidateRuntimes()).To(Succeed())
					Expect(sut.Runtimes).To(HaveKey("pod"))
					Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeFalse())
					Expect(sut.Runtimes["pod"].RuntimeStreamPortForward()).To(BeFalse())
				})

				It("should keep streaming websockets if enabled explicitly", func() {
					sut.Runtimes["pod"] = &config.RuntimeHandler{
						RuntimePath:      validFilePath,
						RuntimeType:      config.RuntimeTypePod,
						StreamWebsockets: new(true),
						MonitorPath:      conmonrs,
						ExecCPUAffinity:  config.ExecCPUAffinityTypeFirst,
					}

					Expect(sut.ValidateRuntimes()).To(Succeed())
					Expect(sut.Runtimes).To(HaveKey("pod"))
					Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeTrue())
					Expect(sut.Runtimes["pod"].RuntimeStreamPortForward()).To(BeTrue())
				})
			})

			Context("with infra_ctr_cpuset", func() {
				It("should not enable streaming websockets by default", func() {
					sut.InfraCtrCPUSet = "0"
					sut.Runtimes["pod"] = &config.RuntimeHandler{
						RuntimePath: validFilePath,
						RuntimeType: config.RuntimeTypePod,
						MonitorPath: conmonrs,
					}

					Expect(sut.ValidateRuntimes()).To(Succeed())
					Expect(sut.Runtimes).To(HaveKey("pod"))
					Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeFalse())
				})

				It("should keep streaming websockets if enabled explicitly", func() {
					sut.InfraCtrCPUSet = "0"
					sut.Runtimes["pod"] = &config.RuntimeHandler{
						RuntimePath:      validFilePath,
						RuntimeType:      config.RuntimeTypePod,
						StreamWebsockets: new(true),
						MonitorPath:      conmonrs,
					}

					Expect(sut.ValidateRuntimes()).To(Succeed())
					Expect(sut.Runtimes).To(HaveKey("pod"))
					Expect(sut.Runtimes["pod"].RuntimeStreamWebsockets()).To(BeTrue())
					Expect(sut.Runtimes["pod"].RuntimeStreamPortForward()).To(BeTrue())
				})
			})
		})

		It(
			"should not serve port forwards from conmon-rs without the port forward feature",
			func() {
				fileName := conmonrsFakeBinary(
					`echo '{ "version": "1.2.0", "features": ["streamingprotocols"] }'`,
				)
				defer os.RemoveAll(fileName)

				sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
					RuntimePath:      validFilePath,
					RuntimeType:      config.RuntimeTypePod,
					StreamWebsockets: new(true),
					MonitorPath:      fileName,
				}

				err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
					config.DefaultRuntime,
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamWebsockets()).To(BeTrue())
				Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamPortForward()).To(BeFalse())
			},
		)

		It("should disable streaming websockets if conmon-rs is < v0.7.0", func() {
			fileName := conmonrsFakeBinary("echo 'error: unexpected argument' >&2 && exit 1")
			defer os.RemoveAll(fileName)

			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath:      validFilePath,
				RuntimeType:      config.RuntimeTypePod,
				StreamWebsockets: new(true),
				MonitorPath:      fileName,
			}

			err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
				config.DefaultRuntime,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamWebsockets()).To(BeFalse())
		})

		It(
			"should not disable streaming websockets if conmon-rs is version is not retrievable",
			func() {
				fileName := conmonrsFakeBinary("exit 1")
				defer os.RemoveAll(fileName)

				sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
					RuntimePath:      validFilePath,
					RuntimeType:      config.RuntimeTypePod,
					StreamWebsockets: new(true),
					MonitorPath:      fileName,
				}

				err := sut.Runtimes[config.DefaultRuntime].ValidateWebsocketStreaming(
					config.DefaultRuntime,
				)
				Expect(err).To(HaveOccurred())
				Expect(sut.Runtimes[config.DefaultRuntime].RuntimeStreamWebsockets()).To(BeTrue())
			},
		)
	})

	t.Describe("ValidateConmonPath", func() {
		It("should succeed with valid file in $PATH", func() {
			// Given
			sut.Conmon = ""
			handler := &config.RuntimeHandler{MonitorPath: ""}

			// When
			err := sut.ValidateConmonPath(validConmonPath(), handler)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(handler.MonitorPath).To(Equal(validConmonPath()))
		})

		It("should fail with invalid file in $PATH", func() {
			// Given
			handler := &config.RuntimeHandler{MonitorPath: ""}

			// When
			err := sut.ValidateConmonPath(invalidPath, handler)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should succeed with valid file outside $PATH", func() {
			// Given
			handler := &config.RuntimeHandler{MonitorPath: validConmonPath()}

			// When
			err := sut.ValidateConmonPath("", handler)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail with invalid file outside $PATH", func() {
			// Given
			handler := &config.RuntimeHandler{MonitorPath: invalidPath}

			// When
			err := sut.ValidateConmonPath("", handler)

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("ValidateImageConfig", func() {
		It("should succeed with default config", func() {
			// Given
			// When
			err := sut.ImageConfig.Validate(false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed on execution and writing permissions", func() {
			// Given
			signaturePolicyDir := t.MustTempDir("signature-policy-dir-")
			Expect(os.RemoveAll(signaturePolicyDir)).NotTo(HaveOccurred())
			sut.SignaturePolicyDir = signaturePolicyDir

			namespacedAuthDir := t.MustTempDir("namespaced-auth-dir-")
			Expect(os.RemoveAll(namespacedAuthDir)).NotTo(HaveOccurred())
			sut.NamespacedAuthDir = namespacedAuthDir

			// When
			err := sut.ImageConfig.Validate(true)

			// Then
			Expect(err).ToNot(HaveOccurred())

			for _, dir := range []string{signaturePolicyDir, namespacedAuthDir} {
				_, err := os.Stat(dir)
				Expect(err).NotTo(HaveOccurred())
			}
		})

		It("should fail with a security profile max size above 64 MiB", func() {
			// Given
			sut.SecurityProfileMaxSize = 64*1024*1024 + 1

			// When
			err := sut.ImageConfig.Validate(false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with a security profile max size that is not positive", func() {
			// Given
			sut.SecurityProfileMaxSize = 0

			// When
			err := sut.ImageConfig.Validate(false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail when SignaturePolicyDir is not absolute", func() {
			// Given
			sut.SignaturePolicyDir = "./wrong/path"

			// When
			err := sut.ImageConfig.Validate(false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail when NamespacedAuthDir is not absolute", func() {
			// Given
			sut.NamespacedAuthDir = "./wrong/path"

			// When
			err := sut.ImageConfig.Validate(false)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail when PauseImage is invalid", func() {
			// Given
			sut.PauseImage = "//NOT:a valid image reference!"

			// When
			err := sut.ImageConfig.Validate(false)

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("ImageConfig.ParsePauseImage", func() {
		It("should succeed with the default value", func() {
			// Given
			sut.PauseImage = config.DefaultPauseImage

			// When
			ref, err := sut.ParsePauseImage()

			// Then
			Expect(err).ToNot(HaveOccurred())
			// DefaultPauseImage is using a canonical form where this comparison is expected to work.
			Expect(ref.StringForOutOfProcessConsumptionOnly()).To(Equal(config.DefaultPauseImage))
		})

		It("should succeed with a name-only value", func() {
			// Given
			sut.PauseImage = "registry.k8s.io/pause"

			// When
			ref, err := sut.ParsePauseImage()

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(
				ref.StringForOutOfProcessConsumptionOnly(),
			).To(Equal("registry.k8s.io/pause:latest"))
		})

		It("should succeed with a short name", func() {
			// NOTE: This behavior is undocumented. Users are expected to provide a
			// name with a registry

			// Given
			sut.PauseImage = "short:notlatest"

			// When
			ref, err := sut.ParsePauseImage()

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(
				ref.StringForOutOfProcessConsumptionOnly(),
			).To(Equal("docker.io/library/short:notlatest"))
		})

		It("should fail with an invalid value", func() {
			// Given
			sut.PauseImage = "//THIS is:very!invalid="

			// When
			_, err := sut.ParsePauseImage()

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("ValidateNetworkConfig", func() {
		It("should succeed with default config", func() {
			// Given
			// When
			err := sut.NetworkConfig.Validate(false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed during runtime", func() {
			// Given
			sut = runtimeValidConfig()

			// When
			err := sut.NetworkConfig.Validate(true)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should create the NetworkDir", func() {
			// Given
			tmpDir := t.MustTempDir("network")
			Expect(os.RemoveAll(tmpDir)).ToNot(HaveOccurred())

			sut.NetworkDir = tmpDir
			sut.PluginDirs = []string{validDirPath}

			// When
			err := sut.NetworkConfig.Validate(true)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail on invalid NetworkDir", func() {
			// Given
			tmpfile := path.Join(os.TempDir(), "wrong-file")
			file, err := os.Create(tmpfile)
			Expect(err).ToNot(HaveOccurred())
			file.Close()

			defer os.Remove(tmpfile)

			sut.NetworkDir = tmpfile
			sut.PluginDirs = []string{}

			// When
			err = sut.NetworkConfig.Validate(true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on invalid PluginDirs", func() {
			// Given
			sut.NetworkDir = validDirPath
			sut.PluginDirs = []string{invalidPath}

			// When
			err := sut.NetworkConfig.Validate(true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should succeed on having PluginDir", func() {
			// Given
			sut.NetworkDir = validDirPath
			sut.PluginDir = validDirPath
			sut.PluginDirs = []string{}

			// When
			err := sut.NetworkConfig.Validate(true)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed in appending PluginDir to PluginDirs", func() {
			// Given
			sut.NetworkDir = validDirPath
			sut.PluginDir = validDirPath
			sut.PluginDirs = []string{}

			// When
			err := sut.NetworkConfig.Validate(true)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.NetworkConfig.PluginDirs[0]).To(Equal(validDirPath))
		})

		It("should fail in validating invalid PluginDir", func() {
			// Given
			sut.NetworkDir = validDirPath
			sut.PluginDir = invalidPath
			sut.PluginDirs = []string{}

			// When
			err := sut.NetworkConfig.Validate(true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail on negative CNIStatusGracePeriod", func() {
			// Given
			sut.CNIStatusGracePeriod = -1 * time.Second

			// When
			err := sut.NetworkConfig.Validate(false)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must not be negative"))
		})

		It("should succeed with zero CNIStatusGracePeriod", func() {
			// Given
			sut.CNIStatusGracePeriod = 0

			// When
			err := sut.NetworkConfig.Validate(false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed with positive CNIStatusGracePeriod", func() {
			// Given
			sut.CNIStatusGracePeriod = 30 * time.Second

			// When
			err := sut.NetworkConfig.Validate(false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})
	})

	t.Describe("ValidateRootConfig", func() {
		It("should succeed with default config", func() {
			// Given
			// When
			err := sut.RootConfig.Validate(false)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should succeed during runtime", func() {
			if isRootless() {
				Skip("this test does not work rootless")
			}

			// Given
			sut = runtimeValidConfig()

			// When
			err := sut.RootConfig.Validate(true)

			// Then
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail on invalid LogDir", func() {
			// Given
			sut.LogDir = "/dev/null"

			// When
			err := sut.RootConfig.Validate(true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with non absolute log_dir", func() {
			// Given
			sut.LogDir = "test"

			// When
			err := sut.Validate(true)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should get default storage options when options are empty", func() {
			if isRootless() {
				Skip("this test does not work rootless")
			}

			// Given
			defaultStore, err := storage.GetStore(storage.StoreOptions{})
			Expect(err).ToNot(HaveOccurred())

			sut.RunRoot = ""
			sut.Root = ""
			sut.Storage = ""
			sut.StorageOptions = make([]string, 0)
			// this must be set in case pinns isn't downloaded to the $PATH
			sut.PinnsPath = alwaysPresentPath

			// When
			err = sut.Validate(true)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.RootConfig.RunRoot).To(Equal(defaultStore.RunRoot()))
			Expect(sut.RootConfig.Root).To(Equal(defaultStore.GraphRoot()))
			Expect(sut.RootConfig.Storage).To(Equal(defaultStore.GraphDriverName()))
			Expect(sut.RootConfig.StorageOptions).To(Equal(defaultStore.GraphOptions()))
		})

		It("should override default storage options", func() {
			if isRootless() {
				Skip("this test does not work rootless")
			}

			// Given
			defaultStore, err := storage.GetStore(storage.StoreOptions{})
			Expect(err).ToNot(HaveOccurred())

			sut.RunRoot = alwaysPresentPath
			sut.Root = alwaysPresentPath
			// this must be set in case pinns isn't downloaded to the $PATH
			sut.PinnsPath = alwaysPresentPath

			// When
			err = sut.Validate(true)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.RootConfig.RunRoot).NotTo(Equal(defaultStore.RunRoot()))
			Expect(sut.RootConfig.Root).NotTo(Equal(defaultStore.GraphRoot()))
		})
	})

	t.Describe("ToFile", func() {
		It("should succeed with default config", func() {
			// Given
			tmpfile := t.MustTempFile("config")

			// When
			err := sut.ToFile(tmpfile)

			// Then
			Expect(err).ToNot(HaveOccurred())
			_, err = os.Stat(tmpfile)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should fail with invalid path", func() {
			// Given
			// When
			err := sut.ToFile(invalidPath)

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	t.Describe("UpdateFromFile", func() {
		It("should succeed with custom config", func() {
			// Given
			f := t.MustTempFile("config")
			Expect(os.WriteFile(f,
				[]byte(`
					[crio]
					storage_driver = "overlay2"
					[crio.runtime]
					pids_limit = 2048`,
				), 0),
			).To(Succeed())

			// When
			err := sut.UpdateFromFile(context.Background(), f)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Storage).To(Equal("overlay2"))
			Expect(sut.Runtimes).To(HaveLen(1))
			Expect(sut.Runtimes).To(HaveKey(config.DefaultRuntime))
			Expect(sut.PidsLimit).To(BeEquivalentTo(2048))
		})

		It("should inherit storage_options from storage.conf and remove duplicates", func() {
			f := t.MustTempFile("config")
			// Given
			Expect(os.WriteFile(f,
				[]byte(`
					[crio]
					storage_option = [
						"foo=bar",
					]`,
				), 0),
			).To(Succeed())

			for _, tc := range []struct {
				opts   []string
				expect []string
			}{
				{[]string{"option1=v1", "option2=v2", "option3=v3"}, []string{"option1=v1", "option2=v2", "option3=v3", "foo=bar"}},
				{[]string{"option1=v1", "option3=v3", "option2=v2", "option3=v3"}, []string{"option1=v1", "option2=v2", "option3=v3", "foo=bar"}},
				{[]string{"option1=v1", "option2=v2", "option3=v3", "option1=v1"}, []string{"option2=v2", "option3=v3", "option1=v1", "foo=bar"}},
				{[]string{"option1=v1", "option2=v2", "option3=v3", "option4=v4", "option3=v3", "option1=v1"}, []string{"option2=v2", "option4=v4", "option3=v3", "option1=v1", "foo=bar"}},
			} {
				// When
				defaultcfg := defaultConfig()
				defaultcfg.StorageOptions = tc.opts
				err := defaultcfg.UpdateFromFile(context.Background(), f)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(defaultcfg.RootConfig.StorageOptions).To(Equal(tc.expect))
			}
		})

		It("should inherit graphroot from storage.conf if crio root is empty", func() {
			f := t.MustTempFile("config")
			for _, tc := range []struct {
				criocfg   []byte
				graphRoot string
				expect    string
			}{
				{[]byte(`
				[crio]
				root = ""
				`,
				), "/test/storage", "/test/storage"},
				{[]byte(`
				[crio]
				root = "/test/crio/storage"
				`,
				), "/test/storage", "/test/crio/storage"},
			} {
				Expect(os.WriteFile(f, tc.criocfg, 0)).To(Succeed())
				// When
				defaultcfg := defaultConfig()
				defaultcfg.Root = tc.graphRoot
				err := defaultcfg.UpdateFromFile(context.Background(), f)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(defaultcfg.Root).To(Equal(tc.expect))
			}
		})

		It("should inherit runroot from storage.conf if crio runroot is empty", func() {
			f := t.MustTempFile("config")
			for _, tc := range []struct {
				criocfg []byte
				runRoot string
				expect  string
			}{
				{[]byte(`
				[crio]
				runroot = ""
				`,
				), "/test/storage", "/test/storage"},
				{[]byte(`
				[crio]
				runroot = "/test/crio/storage"
				`,
				), "/test/storage", "/test/crio/storage"},
			} {
				Expect(os.WriteFile(f, tc.criocfg, 0)).To(Succeed())
				// When
				defaultcfg := defaultConfig()
				defaultcfg.RunRoot = tc.runRoot
				err := defaultcfg.UpdateFromFile(context.Background(), f)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(defaultcfg.RunRoot).To(Equal(tc.expect))
			}
		})

		It("should inherit runroot from storage.conf if crio runroot is empty", func() {
			f := t.MustTempFile("config")
			for _, tc := range []struct {
				criocfg       []byte
				storageDriver string
				expect        string
			}{
				{[]byte(`
				[crio]
				storage_driver = ""
				`,
				), "/test/storage", "/test/storage"},
				{[]byte(`
				[crio]
				storage_driver = "/test/crio/storage"
				`,
				), "/test/storage", "/test/crio/storage"},
			} {
				Expect(os.WriteFile(f, tc.criocfg, 0)).To(Succeed())
				// When
				defaultcfg := defaultConfig()
				defaultcfg.Storage = tc.storageDriver
				err := defaultcfg.UpdateFromFile(context.Background(), f)

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(defaultcfg.Storage).To(Equal(tc.expect))
			}
		})

		It("should succeed with custom runtime", func() {
			// Given
			f := t.MustTempFile("config")
			Expect(os.WriteFile(f,
				[]byte("[crio.runtime.runtimes.foo]"), 0),
			).To(Succeed())

			// When
			err := sut.UpdateFromFile(context.Background(), f)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Runtimes).To(HaveLen(2))
			Expect(sut.Runtimes).To(HaveKey("foo"))
		})

		It("should succeed with additional runtime", func() {
			// Given
			f := t.MustTempFile("config")
			Expect(os.WriteFile(f,
				[]byte(`
					[crio.runtime.runtimes.crun]
					[crio.runtime.runtimes.foo]
				`), 0),
			).To(Succeed())

			// When
			err := sut.UpdateFromFile(context.Background(), f)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Runtimes).To(HaveLen(2))
			Expect(sut.Runtimes).To(HaveKey("foo"))
			Expect(sut.Runtimes).To(HaveKey(config.DefaultRuntime))
		})

		It("should succeed with additional runtime with inheritance", func() {
			// Given
			f := t.MustTempFile("config")
			Expect(os.WriteFile(f,
				[]byte(`
					[crio.runtime.runtimes.crun]
					[crio.runtime.runtimes.foo]
					inherit_default_runtime = true
				`), 0),
			).To(Succeed())

			// When
			err := sut.UpdateFromFile(context.Background(), f)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Runtimes).To(HaveLen(2))
			Expect(sut.Runtimes).To(HaveKey("foo"))
			Expect(sut.Runtimes).To(HaveKey(config.DefaultRuntime))
			Expect(sut.Runtimes["foo"].InheritDefaultRuntime).To(BeTrue())
		})

		It("should fail when file does not exist", func() {
			// Given
			// When
			err := sut.UpdateFromFile(context.Background(), "/invalid/file")

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail when toml decode fails", func() {
			// Given
			// When
			err := sut.UpdateFromFile(context.Background(), "config.go")

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail with invalid cni_status_grace_period duration string", func() {
			// Given
			f := t.MustTempFile("config")
			Expect(os.WriteFile(f,
				[]byte(`
					[crio.network]
					cni_status_grace_period = "bogus"`,
				), 0),
			).To(Succeed())

			// When
			err := sut.UpdateFromFile(context.Background(), f)

			// Then
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid duration"))
		})
	})

	t.Describe("GetData", func() {
		It("should succeed with default config", func() {
			// Given
			// When
			config := sut.GetData()

			// Then
			Expect(config).NotTo(BeNil())
			Expect(config).To(Equal(sut))
		})

		It("should succeed with empty config", func() {
			// Given
			sut := &config.Config{}

			// When
			config := sut.GetData()

			// Then
			Expect(config).NotTo(BeNil())
			Expect(config).To(Equal(sut))
		})

		It("should succeed with nil config", func() {
			// Given
			var sut *config.Config

			// When
			config := sut.GetData()

			// Then
			Expect(config).To(BeNil())
		})
	})

	t.Describe("ToBytes", func() {
		It("should succeed", func() {
			// Given
			// When
			res, err := sut.ToBytes()

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(res).NotTo(BeNil())
		})
	})

	t.Describe("UpdateFromPath", func() {
		It("should succeed with the correct priority", func() {
			// Given
			Expect(sut.LogLevel).To(Equal("info"))

			configDir := t.MustTempDir("config-dir")
			Expect(os.WriteFile(
				filepath.Join(configDir, "00-default"),
				[]byte("[crio.runtime]\nlog_level = \"debug\"\n"),
				0o644,
			)).To(Succeed())
			Expect(os.WriteFile(
				filepath.Join(configDir, "01-my-config"),
				[]byte("[crio.runtime]\nlog_level = \"warning\"\n"),
				0o644,
			)).To(Succeed())

			// When
			err := sut.UpdateFromPath(context.Background(), configDir)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.LogLevel).To(Equal("warning"))
		})

		It("should fail with invalid config", func() {
			// Given
			configDir := t.MustTempDir("config-dir")
			Expect(os.WriteFile(
				filepath.Join(configDir, "00-default"),
				[]byte("[crio.runtime]\nlog_level = true\n"),
				0o644,
			)).To(Succeed())

			// When
			err := sut.UpdateFromPath(context.Background(), configDir)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should succeed with not existing path", func() {
			// Given
			// When
			err := sut.UpdateFromPath(context.Background(), "not-existing")

			// Then
			Expect(err).ToNot(HaveOccurred())
		})
	})

	t.Describe("ValidateRuntimeVMBinaryPattern", func() {
		It(
			"should succeed when using RuntimeTypeVM and runtime_path follows the containerd pattern",
			func() {
				// Given
				sut.Runtimes["kata"] = &config.RuntimeHandler{
					RuntimePath: "containerd-shim-kata-qemu-v2", RuntimeType: config.RuntimeTypeVM,
				}

				// When
				ok := sut.Runtimes["kata"].ValidateRuntimeVMBinaryPattern()

				// Then
				Expect(ok).To(BeTrue())
			},
		)

		It(
			"should succeed when using RuntimeTypeVM and runtime_path is a containerd-shim binary with v1 suffix",
			func() {
				// Given
				sut.Runtimes["runsc"] = &config.RuntimeHandler{
					RuntimePath: "containerd-shim-runsc-v1", RuntimeType: config.RuntimeTypeVM,
				}

				// When
				ok := sut.Runtimes["runsc"].ValidateRuntimeVMBinaryPattern()

				// Then
				Expect(ok).To(BeTrue())
			},
		)

		It("should succeed with gVisor runtime handler (v1 shim with config path)", func() {
			// Given
			sut.Runtimes["runsc"] = &config.RuntimeHandler{
				RuntimePath:       "containerd-shim-runsc-v1",
				RuntimeType:       config.RuntimeTypeVM,
				RuntimeConfigPath: validFilePath,
			}

			// When
			okPattern := sut.Runtimes["runsc"].ValidateRuntimeVMBinaryPattern()
			errPath := sut.Runtimes["runsc"].ValidateRuntimeConfigPath("runsc")

			// Then
			Expect(okPattern).To(BeTrue())
			Expect(errPath).ToNot(HaveOccurred())
		})

		It(
			"should fail when using RuntimeTypeVM and runtime_path does not follow the containerd pattern",
			func() {
				// Given
				sut.Runtimes["kata"] = &config.RuntimeHandler{
					RuntimePath: "kata-runtime", RuntimeType: config.RuntimeTypeVM,
				}

				// When
				ok := sut.Runtimes["kata"].ValidateRuntimeVMBinaryPattern()

				// Then
				Expect(ok).To(BeFalse())
			},
		)

		It(
			"should fail when the binary name only contains the containerd-shim pattern as a substring",
			func() {
				// Given the pattern is anchored, near-miss names that embed
				// containerd-shim-* as a prefix or suffix must not match.
				for _, name := range []string{
					"my-containerd-shim-kata-v2",
					"containerd-shim-runsc-v1.bak",
					"containerd-shim",
				} {
					sut.Runtimes["runsc"] = &config.RuntimeHandler{
						RuntimePath: name, RuntimeType: config.RuntimeTypeVM,
					}

					// When
					ok := sut.Runtimes["runsc"].ValidateRuntimeVMBinaryPattern()

					// Then
					Expect(ok).To(BeFalse(), "expected %q to be rejected", name)
				}
			},
		)
	})

	t.Describe("ValidateRuntimeConfigPath", func() {
		It("should fail with OCI runtime type when runtime_config_path is used", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimeConfigPath: validFilePath, RuntimeType: config.DefaultRuntimeType,
			}

			// When
			err := sut.Runtimes[config.DefaultRuntime].ValidateRuntimeConfigPath(
				config.DefaultRuntime,
			)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It(
			"should fail with VM runtime type and runtime_config_path points to an invalid path",
			func() {
				// Given
				sut.Runtimes["kata"] = &config.RuntimeHandler{
					RuntimeConfigPath: invalidPath, RuntimeType: config.RuntimeTypeVM,
				}

				// When
				err := sut.Runtimes["kata"].ValidateRuntimeConfigPath("kata")

				// Then
				Expect(err).To(HaveOccurred())
			},
		)

		It(
			"should succeed with VM runtime type and runtime_config_path points to a valid path",
			func() {
				// Given
				sut.Runtimes["kata"] = &config.RuntimeHandler{
					RuntimeConfigPath: validFilePath, RuntimeType: config.RuntimeTypeVM,
				}

				// When
				err := sut.Runtimes["kata"].ValidateRuntimeConfigPath("kata")

				// Then
				Expect(err).ToNot(HaveOccurred())
			},
		)

		It(
			"should succeed with empty runtime type and runtime_config_path when inheriting from default",
			func() {
				// Given
				sut.Runtimes["inherited"] = &config.RuntimeHandler{
					RuntimeConfigPath:     invalidPath,
					RuntimeType:           "invalid",
					InheritDefaultRuntime: true,
				}
				// When
				err := sut.ValidateRuntimes()

				// Then
				Expect(err).ToNot(HaveOccurred())
				Expect(sut.Runtimes).To(HaveKey(sut.DefaultRuntime))
				Expect(sut.Runtimes).To(HaveKey("inherited"))

				// When
				Expect(
					sut.Runtimes["inherited"].RuntimePath,
				).To(Equal(sut.Runtimes[sut.DefaultRuntime].RuntimePath))
			},
		)
	})

	t.Describe("RuntimeHandlerFeatures", func() {
		DescribeTable("preserves validated RRO support when loading runtime features",
			func(supported bool) {
				handler := &config.RuntimeHandler{}
				handler.SetRuntimeSupportsRROMounts(supported)

				// Runtime-provided JSON must not override the kernel-validated capability.
				err := handler.LoadRuntimeFeatures(fmt.Appendf(nil, `{
					"ociVersionMin": "1.0.0",
					"ociVersionMax": "1.2.0",
					"RecursiveReadOnlyMounts": %t,
					"linux": {"mountExtensions": {"idmap": {"enabled": true}}}
				}`, !supported))

				Expect(err).NotTo(HaveOccurred())
				Expect(handler.RuntimeSupportsRROMounts()).To(Equal(supported))
				Expect(handler.RuntimeSupportsIDMap()).To(BeTrue())
			},
			Entry("enabled internally", true),
			Entry("disabled internally", false),
		)

		It("should fail to load runtime features with nothing to load", func() {
			// Given
			handler := &config.RuntimeHandler{}

			err := handler.LoadRuntimeFeatures([]byte(``))

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail to load runtime features with an empty document", func() {
			// Given
			handler := &config.RuntimeHandler{}

			err := handler.LoadRuntimeFeatures([]byte(`{}`))

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail to load OCI runtime features when required attributes are missing", func() {
			// Given
			handler := &config.RuntimeHandler{}

			err := handler.LoadRuntimeFeatures(
				[]byte(`
					{
					  "ociVersionMin": "1.0.0",
					  "mountOptions": ["ro"]
					}
				`),
			)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail to load OCI runtime features when malformed document is used", func() {
			// Given
			handler := &config.RuntimeHandler{}

			err := handler.LoadRuntimeFeatures(
				[]byte(`
					{
					  "ociVersionMin": "1.0.0",
					  "ociVersionMax": "1.2.0",
					  "mountOptions": ["ro",]
					}
				`),
			)

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should succeed to load OCI runtime features with support for RRO mounts", func() {
			// Given
			handler := &config.RuntimeHandler{}

			err := handler.LoadRuntimeFeatures(
				[]byte(`
					{
					  "ociVersionMin": "1.0.0",
					  "ociVersionMax": "1.2.0",
					  "mountOptions": ["ro", "rro"]
					}
				`),
			)

			// Then
			Expect(err).ToNot(HaveOccurred())

			// When
			ok := handler.RuntimeSupportsMountFlag("rro")

			// Then
			Expect(ok).To(BeTrue())
		})

		It("should succeed to load OCI runtime features with support for cgroup namespace", func() {
			// Given
			handler := &config.RuntimeHandler{}

			err := handler.LoadRuntimeFeatures(
				[]byte(`
					{
					  "ociVersionMin": "1.0.0",
					  "ociVersionMax": "1.2.0",
					  "linux": {
					    "namespaces": ["cgroup", "ipc", "mount", "network", "pid", "user", "uts"]
					  }
					}
				`),
			)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(handler.RuntimeSupportsCgroupNamespace()).To(BeTrue())
		})

		It("should not report cgroup namespace support when not advertised", func() {
			// Given
			handler := &config.RuntimeHandler{}

			err := handler.LoadRuntimeFeatures(
				[]byte(`
					{
					  "ociVersionMin": "1.0.0",
					  "ociVersionMax": "1.2.0",
					  "linux": {
					    "namespaces": ["ipc", "mount", "network", "pid", "user", "uts"]
					  }
					}
				`),
			)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(handler.RuntimeSupportsCgroupNamespace()).To(BeFalse())
		})

		It("should succeed to load OCI runtime features with support for ID-mapping", func() {
			// Given
			handler := &config.RuntimeHandler{}

			err := handler.LoadRuntimeFeatures(
				[]byte(`
					{
					  "ociVersionMin": "1.0.0",
					  "ociVersionMax": "1.2.0",
					  "linux": {
					    "mountExtensions": {
					      "idmap": {
					        "enabled": true
					      }
					    }
					  }
					}
				`),
			)

			// Then
			Expect(err).ToNot(HaveOccurred())

			// When
			ok := handler.RuntimeSupportsIDMap()

			// Then
			Expect(ok).To(BeTrue())
		})
	})

	t.Describe("ValidateContainerCreateTimeout", func() {
		It("should set default timeout when not configured", func() {
			// Given
			handler := &config.RuntimeHandler{}

			// When
			handler.ValidateContainerCreateTimeout("test-runtime")

			// Then
			Expect(handler.ContainerCreateTimeout).To(Equal(int64(240)))
		})

		It("should use configured timeout when valid", func() {
			// Given
			handler := &config.RuntimeHandler{
				ContainerCreateTimeout: 600, // 10 minutes
			}

			// When
			handler.ValidateContainerCreateTimeout("test-runtime")

			// Then
			Expect(handler.ContainerCreateTimeout).To(Equal(int64(600)))
		})

		It("should set minimum timeout when below minimum", func() {
			// Given
			handler := &config.RuntimeHandler{
				ContainerCreateTimeout: 15, // Below minimum of 30
			}

			// When
			handler.ValidateContainerCreateTimeout("test-runtime")

			// Then
			Expect(handler.ContainerCreateTimeout).To(Equal(int64(30)))
		})

		It("should allow minimum timeout", func() {
			// Given
			handler := &config.RuntimeHandler{
				ContainerCreateTimeout: 30, // Exactly minimum
			}

			// When
			handler.ValidateContainerCreateTimeout("test-runtime")

			// Then
			Expect(handler.ContainerCreateTimeout).To(Equal(int64(30)))
		})

		It("should handle zero timeout by setting default", func() {
			// Given
			handler := &config.RuntimeHandler{
				ContainerCreateTimeout: 0,
			}

			// When
			handler.ValidateContainerCreateTimeout("test-runtime")

			// Then
			Expect(handler.ContainerCreateTimeout).To(Equal(int64(240)))
		})

		It("should handle negative timeout by setting minimum", func() {
			// Given
			handler := &config.RuntimeHandler{
				ContainerCreateTimeout: -10,
			}

			// When
			handler.ValidateContainerCreateTimeout("test-runtime")

			// Then
			Expect(handler.ContainerCreateTimeout).To(Equal(int64(30)))
		})

		It("should set different timeouts for different runtime handlers", func() {
			// Given
			sut.Runtimes[config.DefaultRuntime] = &config.RuntimeHandler{
				RuntimePath:            validFilePath,
				ContainerCreateTimeout: 300, // 5 minutes for OCI runtime
			}
			sut.Runtimes["kata"] = &config.RuntimeHandler{
				RuntimePath:            validFilePath,
				ContainerCreateTimeout: 600, // 10 minutes for VM runtime
			}

			// When
			err := sut.ValidateRuntimes()

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(sut.Runtimes[config.DefaultRuntime].ContainerCreateTimeout).To(Equal(int64(300)))
			Expect(sut.Runtimes["kata"].ContainerCreateTimeout).To(Equal(int64(600)))
		})
	})

	t.Describe("StatsConfig.Validate", func() {
		It("should succeed with default config", func() {
			// Given
			// When
			err := sut.StatsConfig.Validate()

			// Then
			Expect(err).NotTo(HaveOccurred())
		})

		It("should succeed with valid config", func() {
			// Given
			sut.IncludedPodMetrics = []string{"cpu", "memory"}

			// When
			err := sut.StatsConfig.Validate()

			// Then
			Expect(err).NotTo(HaveOccurred())
		})

		It("should succeed with all", func() {
			// Given
			sut.IncludedPodMetrics = []string{"all"}

			// When
			err := sut.StatsConfig.Validate()

			// Then
			Expect(err).NotTo(HaveOccurred())
		})

		It("should fail with invalid metric", func() {
			// Given
			sut.IncludedPodMetrics = []string{"invalid"}

			// When
			err := sut.StatsConfig.Validate()

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail when all not in the first element", func() {
			// Given
			sut.IncludedPodMetrics = []string{"cpu", "memory", "all"}

			// When
			err := sut.StatsConfig.Validate()

			// Then
			Expect(err).To(HaveOccurred())
		})

		It("should fail when all is not the only one element", func() {
			// Given
			sut.IncludedPodMetrics = []string{"all", "cpu", "memory"}

			// When
			err := sut.StatsConfig.Validate()

			// Then
			Expect(err).To(HaveOccurred())
		})
	})

	// TLSMinVersion configuration tests
	t.Describe("TLSMinVersion", func() {
		It("should validate VersionTLS12 in APIConfig", func() {
			sut.TLSMinVersion = "VersionTLS12"
			Expect(sut.APIConfig.Validate(false)).To(Succeed())
			Expect(sut.APIConfig.GetTLSMinVersion()).To(Equal(uint16(tls.VersionTLS12)))
		})

		It("should validate VersionTLS13 in APIConfig", func() {
			sut.TLSMinVersion = "VersionTLS13"
			Expect(sut.APIConfig.Validate(false)).To(Succeed())
			Expect(sut.APIConfig.GetTLSMinVersion()).To(Equal(uint16(tls.VersionTLS13)))
		})

		It("should fail validation for invalid version string", func() {
			sut.TLSMinVersion = "InvalidTLSVersion"
			Expect(sut.APIConfig.Validate(false)).ToNot(Succeed())
		})

		It("should fail validation for deprecated TLS 1.0", func() {
			sut.TLSMinVersion = "VersionTLS10"
			Expect(sut.APIConfig.Validate(false)).ToNot(Succeed())
		})

		It("should fail validation for deprecated TLS 1.1", func() {
			sut.TLSMinVersion = "VersionTLS11"
			Expect(sut.APIConfig.Validate(false)).ToNot(Succeed())
		})

		It("should default to TLS 1.2 when empty", func() {
			sut.TLSMinVersion = ""
			Expect(sut.APIConfig.Validate(false)).To(Succeed())
			Expect(sut.APIConfig.GetTLSMinVersion()).To(Equal(uint16(tls.VersionTLS12)))
		})
	})

	// TLSCipherSuites configuration tests
	t.Describe("TLSCipherSuites", func() {
		It("should return nil when no cipher suites configured", func() {
			sut.TLSCipherSuites = nil
			Expect(sut.APIConfig.Validate(false)).To(Succeed())
			Expect(sut.APIConfig.GetTLSCipherSuites()).To(BeNil())
		})

		It("should parse valid cipher suite names after Validate", func() {
			sut.TLSMinVersion = "VersionTLS12"
			sut.TLSCipherSuites = []string{"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"}
			Expect(sut.APIConfig.Validate(false)).To(Succeed())
			Expect(sut.APIConfig.GetTLSCipherSuites()).To(HaveLen(1))
		})

		It("should fail validation for unknown cipher suite", func() {
			sut.TLSMinVersion = "VersionTLS12"
			sut.TLSCipherSuites = []string{"UNKNOWN_CIPHER"}
			Expect(sut.APIConfig.Validate(false)).ToNot(Succeed())
		})
	})

	// TLSMinVersion and TLSCipherSuites together tests
	t.Describe("TLSMinVersion and CipherSuites together", func() {
		It("should accept both minVersion and cipher suites for TLS 1.2", func() {
			sut.TLSMinVersion = "VersionTLS12"
			sut.TLSCipherSuites = []string{
				"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
				"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
			}
			Expect(sut.APIConfig.Validate(false)).To(Succeed())
			Expect(sut.APIConfig.GetTLSCipherSuites()).To(HaveLen(2))
		})

		It("should ignore cipher suites when TLS 1.3 is set", func() {
			sut.TLSMinVersion = "VersionTLS13"
			sut.TLSCipherSuites = []string{"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"}
			Expect(sut.APIConfig.Validate(false)).To(Succeed())
			// GetTLSCipherSuites returns nil for TLS 1.3
			Expect(sut.APIConfig.GetTLSCipherSuites()).To(BeNil())
		})

		It("should skip cipher suite validation when TLS 1.3 is set", func() {
			sut.TLSMinVersion = "VersionTLS13"
			// Invalid cipher suite should not cause validation error with TLS 1.3
			sut.TLSCipherSuites = []string{"INVALID_CIPHER_SUITE"}
			Expect(sut.APIConfig.Validate(false)).To(Succeed())
			Expect(sut.APIConfig.GetTLSCipherSuites()).To(BeNil())
		})
	})
})
