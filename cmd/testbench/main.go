// Command testbench flashes real and simulated devices and tests A/B updates on them.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/thin-edge/tedge-testbench/internal/abtest"
	"github.com/thin-edge/tedge-testbench/internal/cache"
	"github.com/thin-edge/tedge-testbench/internal/cloud"
	"github.com/thin-edge/tedge-testbench/internal/device"
	"github.com/thin-edge/tedge-testbench/internal/discover"
	"github.com/thin-edge/tedge-testbench/internal/image"
	"github.com/thin-edge/tedge-testbench/internal/qemu"
	"github.com/thin-edge/tedge-testbench/internal/rescue"
	"github.com/thin-edge/tedge-testbench/internal/server"
	"github.com/thin-edge/tedge-testbench/internal/source"
)

const usage = `Usage:
  testbench build --init FILE [--boot-dir DIR]
      Put the rescue system together.
  testbench setup --device USER@ADDRESS [--target NAME] [--image SOURCE] [options]
      Prepare a Raspberry Pi once: change its bootloader settings, write the first image and
      add the device to the list of targets.
  testbench setup --qemu arm64|amd64 [--target NAME] [--image SOURCE] [options]
      Add a simulated device to the list of targets, and write the first image to its disk.
  testbench start [NAME]
  testbench stop [NAME]
      Switch a simulated device on or off.
  testbench discover [--network NETWORK] [--user USER]
      Search the network for devices that accept a login over SSH, add them to the list of
      targets and update the addresses of known ones.
  testbench targets [NAME]
      Show the list of targets, or everything about one.
  testbench flash --image SOURCE [options]
      Write the image to the SD card and wait for the device to boot from it.
  testbench test --image SOURCE --bundle SOURCE [options] [SCENARIO...]
      Flash the image before each scenario, then run it. Scenarios: update, rollback,
      for images with tiny-edge also fallback, and for simulated devices with thin-edge.io also
      power-cut, no-kernel and no-system. Default: update and rollback.
      With --no-flash, test the system that is on the SD card now. With --cloud, connect the
      device to Cumulocity and send the updates from there. Scenarios: damaged, unreachable
      and update. Default: all three.
  testbench fetch --image SOURCE --bundle SOURCE --variant NAME
      Only download, and print the paths.

flash and test use the device that is set up, or the one in --target NAME.

SOURCE is a local file or one of these, together with --variant:
  OWNER/REPO@release        latest release
  OWNER/REPO@release:TAG    a certain release
  OWNER/REPO@pr:NUMBER      build of the newest commit of a pull request
  OWNER/REPO@branch:NAME    newest build of a branch
  OWNER/REPO@run:ID         a certain workflow run

Run "testbench COMMAND --help" for the options.
`

const targetsFile = "targets.yaml"

func main() {
	log.SetFlags(log.Ltime)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// A second Ctrl-C ends the program at once, for example while it unpacks an image.
	context.AfterFunc(ctx, stop)
	if err := run(ctx, os.Args[1:]); err != nil {
		log.Fatalf("error: %v", err)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("no command\n\n" + usage)
	}
	command, args := args[0], args[1:]
	flags := flag.NewFlagSet(command, flag.ExitOnError)
	bootDir := flags.String("boot-dir", "build/boot", "directory with the rescue system")
	if command == "build" {
		init := flags.String("init", "", "static arm64 program that becomes /init")
		flags.Parse(args)
		return rescue.Build(*bootDir, *init)
	}
	if command == "targets" || command == "discover" {
		file := flags.String("targets-file", targetsFile, "file with the list of targets")
		user, network := "", ""
		if command == "discover" {
			flags.StringVar(&user, "user", "root", "user for logging in to the devices")
			flags.StringVar(&network, "network", "", "network to search, for example 192.168.1.0/24 (default: the networks of this computer)")
		}
		flags.Parse(args)
		if command == "targets" {
			return showTargets(*file, flags.Arg(0))
		}
		return runDiscover(ctx, *file, user, network)
	}
	if command == "start" || command == "stop" {
		file := flags.String("targets-file", targetsFile, "file with the list of targets")
		flags.Parse(args)
		return switchQEMU(ctx, *file, flags.Arg(0), command == "start")
	}
	if command != "setup" && command != "flash" && command != "test" && command != "fetch" {
		return fmt.Errorf("unknown command %q\n\n%s", command, usage)
	}

	l := &lab{bootDir: *bootDir}
	flags.StringVar(&l.imageFile, "image", "", "SD card image: a file (.bz2, .gz, .xz, .img, .wic, .sdimg) or a GitHub source")
	flags.StringVar(&l.variant, "variant", "", "which file to take from GitHub, for example tedge-raspios-arm64-tryboot")
	flags.StringVar(&l.downloadDir, "download-dir", "build/downloads", "directory for files from GitHub")
	flags.StringVar(&l.serial, "serial", "", "serial number of a device that is not in the list of targets")
	flags.StringVar(&l.target, "device", "", "address of a device that is not in the list of targets, or USER@ADDRESS (default user: root)")
	flags.StringVar(&l.name, "target", "", "name of the device in the list of targets (default: the only one that is set up)")
	flags.StringVar(&l.targetsFile, "targets-file", targetsFile, "file with the list of targets")
	flags.StringVar(&l.hostIP, "host-ip", "", "address of this computer as set in TFTP_IP (default: found automatically)")
	flags.StringVar(&l.disk, "disk", "/dev/mmcblk0", "disk to write on the device")
	flags.StringVar(&l.cacheDir, "cache-dir", "build/images", "directory for unpacked images")
	maxCache := flags.Int64("max-cache", 40, "GB that downloads and unpacked images may use together, the oldest are deleted first, 0 for no limit")
	minFree := flags.Int64("min-free", 5, "GB to keep free on the disk by deleting downloads and unpacked images, 0 for no limit")
	flags.IntVar(&l.httpPort, "http-port", 8069, "port for the image and the bundle")
	flags.IntVar(&l.tftpPort, "tftp-port", 69, "port for the bootloader, a Raspberry Pi always uses 69")
	flags.DurationVar(&l.flashTimeout, "flash-timeout", 20*time.Minute, "time limit for flashing, including the first boot")
	bundle := ""
	testTimeout := 30 * time.Minute
	imageUser, yes := "root", false
	var simulated qemu.Config
	if command == "setup" {
		flags.StringVar(&imageUser, "image-user", imageUser, "user for logging in to the new image")
		flags.BoolVar(&yes, "yes", false, "don't ask before changing the device")
		flags.StringVar(&simulated.Arch, "qemu", "", "add a simulated device with this processor: arm64 or amd64")
		flags.IntVar(&simulated.Port, "qemu-port", 0, "port on this computer for SSH to the simulated device (default: the first free one from 2201)")
		flags.IntVar(&simulated.Memory, "qemu-memory", 2048, "memory of the simulated device in MB")
		flags.IntVar(&simulated.Disk, "qemu-disk", 16, "size of the disk of the simulated device in GB")
		flags.IntVar(&simulated.CPUs, "qemu-cpus", 0, "processor cores of the simulated device (default: 4, or 1 for amd64)")
	} else {
		flags.BoolVar(&l.noReboot, "no-reboot", false, "don't restart the device over SSH, someone switches it on by hand")
	}
	if command == "test" || command == "fetch" {
		flags.StringVar(&bundle, "bundle", "", "update bundle: a file (.raucb, .mender or .rugixb) or a GitHub source")
	}
	if command == "test" {
		flags.BoolVar(&l.noFlash, "no-flash", false, "test the system that is on the SD card now, --image is not used")
		flags.BoolVar(&l.cloud.use, "cloud", false, "send the update from Cumulocity, with the session in C8Y_HOST, C8Y_TOKEN or C8Y_USER and C8Y_PASSWORD")
		flags.StringVar(&l.cloud.version, "bundle-version", "", "version of the new image for --cloud (default: read from a RAUC bundle, made up for others)")
		flags.BoolVar(&l.cloud.noUpload, "no-upload", false, "with --cloud, let the device fetch the bundle from this computer instead of Cumulocity")
		flags.DurationVar(&testTimeout, "test-timeout", testTimeout, "time limit for each scenario, 1h with --cloud")
	}
	flags.Parse(args)
	l.bootDir = *bootDir
	l.cache = &cache.Cache{Downloads: l.downloadDir, Images: l.cacheDir, Machines: machinesDir, Max: *maxCache << 30, MinFree: *minFree << 30}
	if command == "fetch" {
		return l.fetch(ctx, bundle)
	}
	if command == "setup" {
		if flags.NArg() > 0 {
			return fmt.Errorf("unexpected argument %q", flags.Arg(0))
		}
		if simulated.Arch != "" {
			return l.setupQEMU(ctx, simulated)
		}
		return l.setup(ctx, imageUser, yes)
	}
	if err := l.check(ctx); err != nil {
		return err
	}
	if command == "flash" {
		if flags.NArg() > 0 {
			return fmt.Errorf("unexpected argument %q", flags.Arg(0))
		}
		return l.serve(ctx, l.flash)
	}
	if bundle == "" {
		return errors.New("--bundle is required")
	}
	names, known := []string{"update", "rollback"}, abtest.Names()
	if l.cloud.use {
		names, known = abtest.CloudNames, abtest.CloudNames
		// The agents wait up to 15 minutes before they give up a new system.
		set := false
		flags.Visit(func(f *flag.Flag) { set = set || f.Name == "test-timeout" })
		if !set {
			testTimeout = time.Hour
		}
	}
	if flags.NArg() > 0 {
		names = flags.Args()
	}
	for _, name := range names {
		if !slices.Contains(known, name) {
			return fmt.Errorf("unknown scenario %q, use one of: %s", name, strings.Join(known, ", "))
		}
	}
	for _, name := range []string{abtest.PowerCut, abtest.NoKernel, abtest.NoSystem} {
		if slices.Contains(names, name) && l.qemu == nil {
			return fmt.Errorf("%s only works with a simulated device", name)
		}
	}
	var err error
	if bundle, err = l.resolve(ctx, bundle, source.Bundle); err != nil {
		return fmt.Errorf("--bundle: %w", err)
	}
	if l.cloud.use {
		if l.cloud.client, err = cloud.FromEnv(os.Getenv); err != nil {
			return fmt.Errorf("--cloud: %w", err)
		}
	}
	return l.serve(ctx, func(ctx context.Context) error {
		return l.test(ctx, bundle, names, testTimeout)
	})
}

type lab struct {
	variant, downloadDir, targetsFile string
	// name is the one in the list of targets, if the device comes from there.
	name                                                       string
	scanner                                                    *discover.Scanner
	bootDir, imageFile, serial, target, hostIP, disk, cacheDir string
	httpPort, tftpPort                                         int
	noReboot, noFlash                                          bool
	// oldNames are other names under which the device was known before.
	oldNames     []string
	flashTimeout time.Duration

	cloud struct {
		use, noUpload bool
		version       string
		client        *cloud.Client
	}

	cache *cache.Cache
	// qemu is set if the device is a simulated one.
	qemu   *qemu.Machine
	image  *image.Image
	server *server.Server
	device *device.Device
}

// resolve returns a local path for a file name or a GitHub source.
func (l *lab) resolve(ctx context.Context, text string, kind source.Kind) (string, error) {
	ref, ok, err := source.ParseRef(text)
	if err != nil {
		return "", err
	}
	if !ok {
		if _, err := os.Stat(text); err != nil {
			return "", err
		}
		return text, l.cache.UseFile(text)
	}
	github := source.NewGitHub(l.downloadDir)
	github.Cache = l.cache
	return github.Fetch(ctx, ref, kind, l.variant)
}

func (l *lab) fetch(ctx context.Context, bundle string) error {
	if l.imageFile == "" && bundle == "" {
		return errors.New("--image or --bundle is required")
	}
	for _, item := range []struct {
		text string
		kind source.Kind
	}{{l.imageFile, source.Image}, {bundle, source.Bundle}} {
		if item.text == "" {
			continue
		}
		path, err := l.resolve(ctx, item.text, item.kind)
		if err != nil {
			return err
		}
		fmt.Println(path)
	}
	return nil
}

func (l *lab) check(ctx context.Context) error {
	if !l.noFlash {
		if l.imageFile == "" {
			return errors.New("--image is required")
		}
	}
	if err := l.useTarget(ctx); err != nil {
		return err
	}
	if !l.noFlash && l.qemu == nil {
		if err := l.checkRescue(); err != nil {
			return err
		}
	}
	l.device = l.newDevice()
	if l.hostIP == "" {
		ip, err := localAddress(l.target)
		if err != nil {
			return fmt.Errorf("find the address of this computer, or set --host-ip: %w", err)
		}
		l.hostIP = ip
	}
	return nil
}

// forgetFingerprint removes the old SSH fingerprint, so that a login by hand gives no warning about
// a changed one. A failure doesn't matter for the tests.
func (l *lab) forgetFingerprint(ctx context.Context) {
	var names []string
	var err error
	if l.qemu != nil {
		names = []string{fmt.Sprintf("[%s]:%d", device.Host(l.target), l.qemu.Port)}
	} else if names, err = l.device.Names(ctx); err != nil {
		log.Printf("flash: can't read the host name, the old SSH fingerprint may be left: %v", err)
		names = []string{device.Host(l.target)}
	}
	file, err := device.KnownHosts()
	if err == nil {
		var removed []string
		removed, err = device.Forget(ctx, file, append(names, l.oldNames...))
		if len(removed) > 0 {
			log.Printf("flash: removed the old SSH fingerprint of %s from %s", strings.Join(removed, ", "), file)
		}
	}
	if err != nil {
		log.Printf("flash: can't remove the old SSH fingerprint: %v", err)
	}
}

func (l *lab) checkRescue() error {
	if _, err := os.Stat(l.bootDir + "/rescue.cpio.gz"); err != nil {
		return fmt.Errorf("the rescue system is missing, run \"just build\" first: %w", err)
	}
	return nil
}

// serve keeps the servers running while work runs, so that the bootloader gets a quick answer at
// every restart of the device.
func (l *lab) serve(ctx context.Context, work func(context.Context) error) error {
	web, err := net.Listen("tcp", fmt.Sprintf(":%d", l.httpPort))
	if err != nil {
		return err
	}
	var boot net.PacketConn
	if l.qemu == nil {
		if boot, err = net.ListenPacket("udp4", fmt.Sprintf(":%d", l.tftpPort)); err != nil {
			return fmt.Errorf("%w (on Linux, ports below 1024 need extra rights, see README.md)", err)
		}
	}
	l.server = server.New(l.serial, l.bootDir, fmt.Sprintf("http://%s:%d", l.hostIP, l.httpPort))

	if !l.noFlash {
		if l.imageFile, err = l.resolve(ctx, l.imageFile, source.Image); err != nil {
			return fmt.Errorf("--image: %w", err)
		}
		log.Printf("image: unpacking %s, this takes some minutes the first time", l.imageFile)
		if l.image, err = image.Prepare(l.imageFile, l.cacheDir, l.cache); err != nil {
			return err
		}
	}
	l.cache.MakeRoom(0)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		if err := l.server.Run(ctx, web, boot); err != nil {
			cancel(fmt.Errorf("server stopped: %w", err))
		}
	}()
	if err := work(ctx); err != nil {
		return errors.Join(err, context.Cause(ctx))
	}
	return nil
}

func (l *lab) flash(ctx context.Context) error {
	if l.qemu != nil {
		return l.flashQEMU(ctx)
	}
	return l.flashAfter(ctx, l.restart)
}

// restart brings the device into the rescue system.
func (l *lab) restart(ctx context.Context) error {
	if l.noReboot {
		log.Printf("flash: waiting, switch the device off and on now")
		return nil
	}
	serial, err := l.device.Serial(ctx)
	if err != nil {
		return fmt.Errorf("%w\nIf the device doesn't answer any more, use --no-reboot and switch it off and on", err)
	}
	if !strings.EqualFold(serial, l.serial) {
		return fmt.Errorf("%s has serial %s, not %s: nothing was changed", l.target, serial, l.serial)
	}
	log.Printf("flash: restarting %s into the rescue system", l.target)
	return l.device.Reboot(ctx)
}

// flashAfter offers the rescue system, calls restart and waits until the new system runs.
func (l *lab) flashAfter(ctx context.Context, restart func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, l.flashTimeout)
	defer cancel()

	result := l.server.Arm(l.image.Job(l.disk), l.image.Raw)
	defer l.server.Disarm()
	if err := restart(ctx); err != nil {
		return err
	}
	select {
	case r := <-result:
		if r.Error != "" {
			return errors.New("flash: " + r.Error)
		}
		if err := l.rememberHost(); err != nil {
			log.Printf("flash: can't save that the network start works: %v", err)
		}
	case <-ctx.Done():
		return fmt.Errorf("flash: the rescue system did not finish: %w", ctx.Err())
	}

	log.Printf("flash: waiting for the new system")
	state, err := l.device.WaitForBoot(ctx, "", 5*time.Second)
	if err != nil {
		return err
	}
	log.Printf("flash: device runs the new system from slot %s", state.Slot)
	l.forgetFingerprint(ctx)
	return nil
}

// prepareCloud offers the bundles and returns the function that runs a scenario through Cumulocity.
func (l *lab) prepareCloud(ctx context.Context, t abtest.Test, bundle string, names []string) (run func(context.Context, string) error, cleanUp func(), err error) {
	c := l.cloud.client
	ct := abtest.CloudTest{Test: t, Cloud: c, Version: l.cloud.version}
	if ct.Version == "" {
		if ct.Version, err = image.BundleVersion(bundle); err != nil {
			return nil, nil, err
		}
	}
	if ct.Version == "" {
		ct.Version = "testbench-" + time.Now().Format("20060102.150405")
	}
	var undo []func()
	cleanUp = func() {
		for _, f := range undo {
			f()
		}
	}
	defer func() {
		if err != nil {
			cleanUp()
		}
	}()
	offer := func(file string) (string, error) {
		if l.cloud.noUpload {
			return l.server.ServeBundle(file), nil
		}
		log.Printf("cloud: uploading %s to %s", file, c.Host())
		id, address, err := c.UploadBinary(ctx, file)
		if err != nil {
			return "", err
		}
		undo = append(undo, func() {
			// Also after Ctrl-C
			if err := c.DeleteBinary(context.Background(), id); err != nil {
				log.Printf("cloud: can't delete the uploaded bundle %s: %v", id, err)
			}
		})
		return address, nil
	}
	if slices.ContainsFunc(names, func(name string) bool { return name != "damaged" }) {
		if ct.BundleURL, err = offer(bundle); err != nil {
			return nil, nil, err
		}
	}
	if slices.Contains(names, "damaged") {
		if err = os.MkdirAll(l.cacheDir, 0o755); err != nil {
			return nil, nil, err
		}
		file := filepath.Join(l.cacheDir, "damaged-"+filepath.Base(bundle))
		undo = append(undo, func() { os.Remove(file) }) // Written again by the next test
		if err = image.Damage(bundle, file); err != nil {
			return nil, nil, err
		}
		if ct.DamagedURL, err = offer(file); err != nil {
			return nil, nil, err
		}
	}
	return ct.Run, cleanUp, nil
}

// checkDevice replaces flash if the system on the SD card is tested as it is.
func (l *lab) checkDevice(ctx context.Context) error {
	state, err := l.device.State(ctx)
	if err != nil {
		return err
	}
	if !strings.EqualFold(state.Serial, l.serial) {
		return fmt.Errorf("%s has serial %s, not %s: nothing was changed", l.target, state.Serial, l.serial)
	}
	log.Printf("test: not flashing, device runs from slot %s", state.Slot)
	return nil
}

func (l *lab) test(ctx context.Context, bundle string, names []string, timeout time.Duration) error {
	t := abtest.Test{Device: l.device, BundleURL: l.server.ServeBundle(bundle), Poll: 5 * time.Second}
	if l.qemu != nil {
		l.addFaults(&t, bundle)
	}
	run := t.Run
	if l.cloud.use {
		cloudRun, cleanUp, err := l.prepareCloud(ctx, t, bundle, names)
		if err != nil {
			return err
		}
		defer cleanUp()
		run = cloudRun
	}
	var failed []string
	for _, name := range names {
		log.Printf("test: === %s", name)
		// Without the right device the other scenarios can't give a meaningful result.
		prepare := l.flash
		if l.noFlash {
			prepare = l.checkDevice
		}
		if err := prepare(ctx); err != nil {
			return err
		}
		testCtx, cancel := context.WithTimeout(ctx, timeout)
		err := run(testCtx, name)
		cancel()
		if err != nil {
			log.Printf("test: FAIL %s: %v", name, err)
			failed = append(failed, name)
			continue
		}
		log.Printf("test: PASS %s", name)
	}
	if len(failed) > 0 {
		slices.Sort(failed)
		return fmt.Errorf("failed scenarios: %s", strings.Join(failed, ", "))
	}
	return nil
}

// localAddress returns the address this computer uses to reach the SSH target.
func localAddress(target string) (string, error) {
	conn, err := net.Dial("udp4", net.JoinHostPort(device.Host(target), "9"))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String(), nil
}
