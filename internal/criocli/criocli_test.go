package criocli_test

import (
	"flag"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"github.com/urfave/cli/v2"

	"github.com/cri-o/cri-o/internal/criocli"
)

// The actual test suite.
var _ = t.Describe("CLI", func() {
	const flagName = "flag"

	var (
		slice *cli.StringSlice
		ctx   *cli.Context
	)

	BeforeEach(func() {
		flagSet := flag.NewFlagSet(flagName, flag.ExitOnError)
		slice = cli.NewStringSlice()
		flagSet.Var(slice, flagName, "")
		ctx = cli.NewContext(nil, flagSet, nil)
	})

	DescribeTable("should parse comma separated flags", func(values ...string) {
		// Given
		for _, v := range values {
			Expect(slice.Set(v)).To(Succeed())
		}

		// When
		res := criocli.StringSliceTrySplit(ctx, flagName)

		// Then
		Expect(res).NotTo(BeNil())
		Expect(res).To(HaveLen(3))
		Expect(res).To(ContainElements("a", "b", "c"))
	},
		Entry("dense", "a,b,c"),
		Entry("trim", "   a   , b   ,    c"),
		Entry("separated", "a", "b", "c"),
	)

	It("should return a copy of the slice", func() {
		// Given
		Expect(slice.Set("value1")).To(Succeed())
		Expect(slice.Set("value2")).To(Succeed())

		// When
		res := criocli.StringSliceTrySplit(ctx, flagName)
		res[0] = "value3"

		// Then
		Expect(slice.Value()[0]).To(Equal("value1"))
	})
})

// The actual test suite for zsh completion quoting.
var _ = t.Describe("completion generation", func() {
	DescribeTable("should quote and escape strings correctly", func(name, usage, expected string) {
		// When
		result := criocli.ZshQuoteCmd(name, usage)

		// Then
		Expect(result).To(Equal(expected))
	},
		Entry(
			"should use single quotes by default",
			"foo", "description of foo",
			"'foo:description of foo'",
		),
		Entry(
			"should use double quotes for strings containing single quotes",
			"bar", "bar's description",
			"\"bar:bar's description\"",
		),
		Entry(
			"should not escape $'s within single quotes",
			"foobar", "foobar handles $FOOBAR",
			"'foobar:foobar handles $FOOBAR'",
		),
		Entry(
			"should escape $'s within double quotes",
			"barfoo", "barfoo's usage $needs $escaped $dollars",
			"\"barfoo:barfoo's usage \\$needs \\$escaped \\$dollars\"",
		),
	)
})

// CLI Flags/Parameter test suite.
var _ = t.Describe("CLI Flags", func() {
	const flagName = "crio"

	var (
		flagSet      *flag.FlagSet
		ctx          *cli.Context
		app          *cli.App
		err          error
		commandFlags []cli.Flag
	)

	BeforeEach(func() {
		flagSet = flag.NewFlagSet(flagName, flag.ExitOnError)
		app = cli.NewApp()
		ctx = cli.NewContext(app, flagSet, nil)
	})

	It("Flag test hostnetwork-disable-selinux", func() {
		// Default Config
		app.Flags, app.Metadata, err = criocli.GetFlagsAndMetadata()
		Expect(err).ToNot(HaveOccurred())
		config, err := criocli.GetConfigFromContext(ctx)
		Expect(err).ToNot(HaveOccurred())

		// Then
		Expect(config.RuntimeConfig.HostNetworkDisableSELinux).To(BeTrue())

		// Set Config & Merge
		setFlag := &cli.BoolFlag{
			Name:       "hostnetwork-disable-selinux",
			Value:      false,
			HasBeenSet: true,
		}
		err = setFlag.Apply(flagSet)
		Expect(err).ToNot(HaveOccurred())

		ctx.Command.Flags = append(commandFlags, setFlag)
		config, err = criocli.GetAndMergeConfigFromContext(ctx)
		Expect(err).ToNot(HaveOccurred())

		// Then
		Expect(config.RuntimeConfig.HostNetworkDisableSELinux).To(Equal(setFlag.Value))
	})

	It("Flag test disable-hostport-mapping", func() {
		// Default Config
		app.Flags, app.Metadata, err = criocli.GetFlagsAndMetadata()
		Expect(err).ToNot(HaveOccurred())
		config, err := criocli.GetConfigFromContext(ctx)
		Expect(err).ToNot(HaveOccurred())

		// Then
		Expect(config.RuntimeConfig.DisableHostPortMapping).To(BeFalse())

		// Set Config & Merge
		setFlag := &cli.BoolFlag{
			Name:       "disable-hostport-mapping",
			Value:      true,
			HasBeenSet: true,
		}
		err = setFlag.Apply(flagSet)
		Expect(err).ToNot(HaveOccurred())

		ctx.Command.Flags = append(commandFlags, setFlag)
		config, err = criocli.GetAndMergeConfigFromContext(ctx)
		Expect(err).ToNot(HaveOccurred())

		// Then
		Expect(config.RuntimeConfig.DisableHostPortMapping).To(BeTrue())
	})

	Context("configuration reload", func() {
		var configPath string

		setFlag := func(name, value string) {
			f := &cli.StringFlag{Name: name}
			Expect(f.Apply(flagSet)).To(Succeed())
			Expect(flagSet.Set(name, value)).To(Succeed())
		}

		BeforeEach(func() {
			configPath = filepath.Join(GinkgoT().TempDir(), "crio.conf")
			Expect(os.WriteFile(configPath, []byte(`
[crio.runtime]
log_level = "warn"

[crio.image]
pause_image = "registry.example.com/pause:from-file"
pause_command = "/pause-from-file"
`), 0o600)).To(Succeed())

			// Reloading validates the default runtime, which is looked up in PATH.
			binDir := GinkgoT().TempDir()
			Expect(
				os.WriteFile(filepath.Join(binDir, "crun"), []byte("#!/bin/sh\nexit 0\n"), 0o700),
			).To(Succeed())
			GinkgoT().Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			level := logrus.GetLevel()

			DeferCleanup(func() { logrus.SetLevel(level) })

			app.Flags, app.Metadata, err = criocli.GetFlagsAndMetadata()
			Expect(err).ToNot(HaveOccurred())

			setFlag("config", configPath)
		})

		It("should keep the flags above the config files", func() {
			// Given
			setFlag("log-level", "debug")
			setFlag("pause-image", "registry.example.com/pause:from-flag")

			config, err := criocli.GetAndMergeConfigFromContext(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(config.LogLevel).To(Equal("debug"))
			Expect(config.PauseImage).To(Equal("registry.example.com/pause:from-flag"))
			Expect(config.PauseCommand).To(Equal("/pause-from-file"))

			// When
			err = config.Reload(ctx.Context)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(config.LogLevel).To(Equal("debug"))
			Expect(config.PauseImage).To(Equal("registry.example.com/pause:from-flag"))
		})

		It("should still pick up changes of options without a flag", func() {
			// Given
			setFlag("log-level", "debug")

			config, err := criocli.GetAndMergeConfigFromContext(ctx)
			Expect(err).ToNot(HaveOccurred())

			Expect(os.WriteFile(configPath, []byte(`
[crio.runtime]
log_level = "warn"

[crio.image]
pause_image = "registry.example.com/pause:updated"
pause_command = "/pause-updated"
`), 0o600)).To(Succeed())

			// When
			err = config.Reload(ctx.Context)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(config.LogLevel).To(Equal("debug"))
			Expect(config.PauseImage).To(Equal("registry.example.com/pause:updated"))
			Expect(config.PauseCommand).To(Equal("/pause-updated"))
		})

		It("should apply the config file when no flag is set", func() {
			// Given
			config, err := criocli.GetAndMergeConfigFromContext(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(config.LogLevel).To(Equal("warn"))

			Expect(os.WriteFile(configPath, []byte(`
[crio.runtime]
log_level = "error"
`), 0o600)).To(Succeed())

			// When
			err = config.Reload(ctx.Context)

			// Then
			Expect(err).ToNot(HaveOccurred())
			Expect(config.LogLevel).To(Equal("error"))
		})
	})
})
