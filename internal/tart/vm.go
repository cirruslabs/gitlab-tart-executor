package tart

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alecthomas/units"
	"github.com/avast/retry-go/v4"
	"github.com/cirruslabs/gitlab-tart-executor/internal/dialer"
	"github.com/cirruslabs/gitlab-tart-executor/internal/gitlab"
	"golang.org/x/crypto/ssh"
)

const (
	TartCommandName         = "tart"
	TartCommandHomebrewPath = "/opt/homebrew/bin/tart"
)

var (
	ErrTartNotFound = errors.New("tart command not found")
	ErrTartFailed   = errors.New("tart command returned non-zero exit code")
	ErrVMFailed     = errors.New("VM errored")
)

// How many times and how often to check whether the guest has grown
// its root filesystem after "tart set --disk-size": the first check
// happens immediately, so the total wait time is at most 40 seconds.
const (
	diskResizeCheckAttempts = 3
	diskResizeCheckInterval = 20 * time.Second
)

// diskResizeTolerance accounts for the partitions that precede the root
// APFS container (e.g. the ~0.5 GB Apple_APFS_ISC) and the partition table.
const diskResizeTolerance = uint64(units.GiB)

type VM struct {
	id              string
	resizedDiskSize uint64
}

type VMInfo struct {
	OS   string `json:"os"`
	Disk uint64 `json:"disk"`
}

func ExistingVM(gitLabEnv gitlab.Env) *VM {
	return &VM{
		id: gitLabEnv.VirtualMachineID(),
	}
}

func CreateNewVM(
	ctx context.Context,
	name string,
	image string,
	config Config,
	cpuOverride uint64,
	memoryOverride uint64,
	diskSizeOverride uint64,
	additionalCloneAndPullEnv map[string]string,
) (*VM, error) {
	vm := &VM{
		id: name,
	}

	if err := vm.cloneAndConfigure(ctx, image, config, cpuOverride, memoryOverride,
		diskSizeOverride, additionalCloneAndPullEnv); err != nil {
		return nil, fmt.Errorf("failed to clone the VM: %w", err)
	}

	return vm, nil
}

//nolint:funcorder // let's fix this later
func (vm *VM) cloneAndConfigure(
	ctx context.Context,
	image string,
	config Config,
	cpuOverride uint64,
	memoryOverride uint64,
	diskSizeOverride uint64,
	additionalCloneAndPullEnv map[string]string,
) error {
	log.Println("Cloning a new VM...")

	cloneArgs := []string{"clone", image, vm.id}

	if config.InsecurePull {
		cloneArgs = append(cloneArgs, "--insecure")
	}

	if config.PullConcurrency != 0 {
		cloneArgs = append(cloneArgs, "--concurrency",
			strconv.FormatUint(uint64(config.PullConcurrency), 10))
	}

	_, _, err := TartExecWithEnv(ctx, additionalCloneAndPullEnv, cloneArgs...)
	if err != nil {
		return err
	}

	log.Println("Configuring a new VM...")

	if cpuOverride != 0 {
		_, _, err = TartExec(ctx, "set", "--cpu", strconv.FormatUint(cpuOverride, 10), vm.id)
		if err != nil {
			return err
		}
	}

	if memoryOverride != 0 {
		_, _, err = TartExec(ctx, "set", "--memory", strconv.FormatUint(memoryOverride, 10), vm.id)
		if err != nil {
			return err
		}
	}

	if diskSizeOverride != 0 {
		if err := vm.growDisk(ctx, diskSizeOverride); err != nil {
			return err
		}
	}

	if config.RandomMAC {
		_, _, err = TartExec(ctx, "set", "--random-mac", vm.id)
		if err != nil {
			return err
		}
	}

	if config.Display != "" {
		_, _, err = TartExec(ctx, "set", "--display", config.Display, vm.id)
		if err != nil {
			return err
		}
	}

	return nil
}

func (vm *VM) Start(
	config Config,
	gitLabEnv *gitlab.Env,
	customDirectoryMounts []string,
	customDiskMounts []string,
	nested bool,
	env []string,
) error {
	var runArgs = []string{"run"}

	if config.Softnet {
		runArgs = append(runArgs, "--net-softnet")

		if config.SoftnetAllow != "" {
			runArgs = append(runArgs, "--net-softnet-allow", config.SoftnetAllow)
		}
	}

	if config.RootDiskOpts != "" {
		runArgs = append(runArgs, "--root-disk-opts", config.RootDiskOpts)
	}

	if config.Bridged != "" {
		runArgs = append(runArgs, "--net-bridged", config.Bridged)
	}

	if config.Headless {
		runArgs = append(runArgs, "--no-graphics")
	}

	if nested {
		runArgs = append(runArgs, "--nested")
	}

	for _, customDirectoryMount := range customDirectoryMounts {
		runArgs = append(runArgs, "--dir", customDirectoryMount)
	}

	for _, customDiskMount := range customDiskMounts {
		runArgs = append(runArgs, "--disk", customDiskMount)
	}

	if buildsDir, ok := os.LookupEnv(EnvTartExecutorInternalBuildsDirOnHost); ok {
		runArgs = append(runArgs, "--dir", fmt.Sprintf("%s:tag=tart.virtiofs.buildsdir.%s",
			buildsDir, gitLabEnv.JobID))
	}

	if cacheDir, ok := os.LookupEnv(EnvTartExecutorInternalCacheDirOnHost); ok {
		runArgs = append(runArgs, "--dir", fmt.Sprintf("%s:tag=tart.virtiofs.cachedir.%s",
			cacheDir, gitLabEnv.JobID))
	}

	runArgs = append(runArgs, vm.id)

	tartCommandPath, err := tartCommandPath()
	if err != nil {
		return err
	}

	//nolint:gosec,noctx // it's OK to launch a subrocess with variable, plus we can't use context.Context here
	cmd := exec.Command(tartCommandPath, runArgs...)

	// Base environment
	cmd.Env = cmd.Environ()

	// Environment overrides
	cmd.Env = append(cmd.Env, env...)

	outputFile, err := os.OpenFile(vm.tartRunOutputPath(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		return err
	}

	cmd.Stdout = outputFile
	cmd.Stderr = outputFile

	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}

	err = cmd.Start()
	if err != nil {
		return err
	}

	return cmd.Process.Release()
}

func (vm *VM) MonitorTartRunOutput() {
	outputFile, err := os.Open(vm.tartRunOutputPath())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open VM's output file, "+
			"looks like the VM wasn't started in \"prepare\" step?\n")

		return
	}
	defer func() {
		_ = outputFile.Close()
	}()

	for {
		n, err := io.Copy(os.Stdout, outputFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to display VM's output: %v\n", err)

			break
		}
		if n == 0 {
			time.Sleep(100 * time.Millisecond)

			continue
		}
	}
}

func (vm *VM) OpenSSH(ctx context.Context, config Config, dialer dialer.Dialer) (*ssh.Client, error) {
	var ip string
	var err error

	if err := retry.Do(func() error {
		ip, err = vm.IP(ctx, config)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Failed to retrieve IP address of VM %q in 60 seconds: %v, "+
				"will re-try...", vm.id, err)

			return err
		}

		return nil
	}, retry.Context(ctx), retry.DelayType(retry.FixedDelay), retry.Delay(time.Second)); err != nil {
		return nil, err
	}

	addr := fmt.Sprintf("%s:%d", ip, config.SSHPort)

	sshConfig := &ssh.ClientConfig{
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			return nil
		},
		User: config.SSHUsername,
		Auth: []ssh.AuthMethod{
			ssh.Password(config.SSHPassword),
		},
	}

	var sshClient *ssh.Client

	if err := retry.Do(func() error {
		netConn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return err
		}

		sshConn, chans, reqs, err := ssh.NewClientConn(netConn, addr, sshConfig)
		if err != nil {
			return err
		}

		sshClient = ssh.NewClient(sshConn, chans, reqs)
		return nil
	}, retry.Context(ctx), retry.Attempts(0), retry.Delay(time.Second),
		retry.DelayType(retry.FixedDelay)); err != nil {
		return nil, fmt.Errorf("%w: failed to connect via SSH: %v", ErrVMFailed, err)
	}

	return sshClient, nil
}

func (vm *VM) IP(ctx context.Context, config Config) (string, error) {
	resolver := "dhcp"
	if config.Bridged != "" {
		resolver = "arp"
	}
	stdout, _, err := TartExec(ctx, "ip", "--wait", "60", "--resolver", resolver, vm.id)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(stdout), nil
}

func (vm *VM) Info(ctx context.Context) (*VMInfo, error) {
	stdout, _, err := TartExec(ctx, "get", "--format", "json", vm.id)
	if err != nil {
		return nil, err
	}

	var vmInfo VMInfo

	if err := json.Unmarshal([]byte(stdout), &vmInfo); err != nil {
		return nil, err
	}

	return &vmInfo, nil
}

func (vm *VM) Stop() error {
	_, _, err := TartExec(context.Background(), "stop", vm.id)

	return err
}

func (vm *VM) Delete() error {
	_, _, err := TartExec(context.Background(), "delete", vm.id)
	if err != nil {
		return fmt.Errorf("%w: failed to delete VM %s: %v", ErrVMFailed, vm.id, err)
	}

	return nil
}

// WaitForDiskResize waits for the guest to grow its root filesystem after
// the VM's disk was resized by "tart set --disk-size", which happens
// asynchronously after boot (e.g. by the Tart Guest Agent on macOS).
//
// If the guest doesn't grow its root filesystem in time, a warning is
// logged and the VM continues to be used with the current size.
func (vm *VM) WaitForDiskResize(ctx context.Context, sshClient *ssh.Client) error {
	if vm.resizedDiskSize == 0 {
		return nil
	}

	vmInfo, err := vm.Info(ctx)
	if err != nil {
		return err
	}

	if vmInfo.OS != "darwin" {
		log.Printf("Not waiting for the guest to grow its disk, not supported for %q guests\n", vmInfo.OS)

		return nil
	}

	log.Printf("Waiting for the guest to grow its disk to %d GB...\n", vm.resizedDiskSize)

	// Tart uses decimal gigabytes
	diskSizeBytes := vm.resizedDiskSize * 1000 * 1000 * 1000

	var containerSize uint64

	for attempt := 1; ; attempt++ {
		containerSize, err = guestRootContainerSize(sshClient)
		if err != nil {
			log.Printf("Warning: failed to determine the guest's disk size, "+
				"continuing with the current size: %v\n", err)

			return nil
		}

		if containerSize+diskResizeTolerance >= diskSizeBytes {
			log.Println("Guest disk was resized!")

			return nil
		}

		if attempt == diskResizeCheckAttempts {
			break
		}

		log.Printf("Guest disk is not resized yet (%.1f of %d GB), checking again in %s...\n",
			float64(containerSize)/1e9, vm.resizedDiskSize, diskResizeCheckInterval)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(diskResizeCheckInterval):
		}
	}

	log.Printf("Warning: guest did not grow its disk to %d GB (currently %.1f GB), continuing with "+
		"the current size, make sure that the image supports disk resizing "+
		"(see https://tart.run/faq/#disk-resizing)\n", vm.resizedDiskSize, float64(containerSize)/1e9)

	return nil
}

func TartExec(
	ctx context.Context,
	args ...string,
) (string, string, error) {
	return TartExecWithEnv(ctx, nil, args...)
}

func TartExecWithEnv(
	ctx context.Context,
	env map[string]string,
	args ...string,
) (string, string, error) {
	tartCommandPath, err := tartCommandPath()
	if err != nil {
		return "", "", err
	}

	//nolint:gosec // it's OK to launch a subrocess with variable
	cmd := exec.CommandContext(ctx, tartCommandPath, args...)

	// Base environment
	cmd.Env = cmd.Environ()

	// Environment overrides
	for key, value := range env {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", key, value))
	}

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	if err != nil {
		var exitError *exec.ExitError

		if errors.As(err, &exitError) {
			// Tart command failed, redefine the error
			// to be the Tart-specific output
			err = fmt.Errorf("%w: %q", ErrTartFailed, firstNonEmptyLine(stderr.String(), stdout.String()))
		}
	}

	return stdout.String(), stderr.String(), err
}

func firstNonEmptyLine(outputs ...string) string {
	for _, output := range outputs {
		for line := range strings.SplitSeq(output, "\n") {
			if line != "" {
				return line
			}
		}
	}

	return ""
}

func (vm *VM) tartRunOutputPath() string {
	// GitLab Runner redefines the TMPDIR environment variable for
	// custom executors[1] and cleans it up (you can check that by
	// following the "cmdOpts.Dir" xrefs, so we don't need to bother
	// with that ourselves.
	//
	//nolint:lll
	// [1]: https://gitlab.com/gitlab-org/gitlab-runner/-/blob/8f29a2558bd9e72bee1df34f6651db5ba48df029/executors/custom/command/command.go#L53
	return filepath.Join(os.TempDir(), fmt.Sprintf("%s-tart-run-output.log", vm.id))
}

func tartCommandPath() (string, error) {
	result, err := exec.LookPath(TartCommandName)
	if err != nil {
		// Perhaps GitLab Runner was invoked from a launchd user agent
		// with a limited PATH[1], check if Tart is available in the
		// Homebrew's binary directory before completely failing.
		//
		// [1]: https://github.com/cirruslabs/gitlab-tart-executor/issues/47
		_, err := os.Stat(TartCommandHomebrewPath)
		if err == nil {
			return TartCommandHomebrewPath, nil
		}

		return "", fmt.Errorf("%w: %s command not found in PATH, make sure Tart is installed",
			ErrTartNotFound, TartCommandName)
	}

	return result, nil
}

// growDisk resizes the VM's disk to the requested size in gigabytes,
// skipping the resize when the disk is already at least that large,
// because Tart can only increase the disk size.
func (vm *VM) growDisk(ctx context.Context, diskSize uint64) error {
	vmInfo, err := vm.Info(ctx)
	if err != nil {
		return err
	}

	if diskSize <= vmInfo.Disk {
		log.Printf("Requested disk size of %d GB is not larger than the image's disk size "+
			"of %d GB, skipping resize\n", diskSize, vmInfo.Disk)

		return nil
	}

	_, _, err = TartExec(ctx, "set", "--disk-size", strconv.FormatUint(diskSize, 10), vm.id)
	if err != nil {
		return err
	}

	vm.resizedDiskSize = diskSize

	return nil
}

// guestRootContainerSize returns the size of the APFS container
// that holds the guest's root filesystem in bytes.
func guestRootContainerSize(sshClient *ssh.Client) (uint64, error) {
	session, err := sshClient.NewSession()
	if err != nil {
		return 0, err
	}
	defer session.Close()

	output, err := session.Output("diskutil info -plist / | plutil -convert json -o - -")
	if err != nil {
		return 0, err
	}

	var info struct {
		APFSContainerSize uint64 `json:"APFSContainerSize"`
	}

	if err := json.Unmarshal(output, &info); err != nil {
		return 0, err
	}

	return info.APFSContainerSize, nil
}
