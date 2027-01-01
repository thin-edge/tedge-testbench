# tedge-testbench

Prepares devices for tests and runs tests on them. The first use is testing A/B updates on a real
Raspberry Pi 4 or 5, without a power relay and without touching the SD card.

One command flashes a clean image over the network, installs an update bundle through thin-edge.io
or tiny-edge and checks that the device ends up in the right slot.
It works with the RAUC, Mender and Rugix images of
[meta-tedge](https://github.com/thin-edge/meta-tedge) and
[tedge-rugix-image](https://github.com/thin-edge/tedge-rugix-image).

> **Status:** flashing works on a real Raspberry Pi and in an emulator.
> `update` passed on a Raspberry Pi 4 with the Rugix image. `setup` and `rollback` have only run in tests
> without a real Raspberry Pi. See [What to check first](#what-to-check-first).
> [Simulated devices](#simulated-devices) work too, in QEMU. Other boards are planned.

## How it works

1. The bootloader of the Pi always tries the network first, then the SD card.
2. The program `testbench` runs a TFTP server. Normally it answers "file not found", so the Pi goes on to the SD card.
3. To flash, `testbench` offers a rescue system and restarts the Pi over SSH.
4. The rescue system runs from memory. It compares the SD card with the image, writes only the parts
   that differ, reads them back and reports to `testbench`.
5. `testbench` withdraws the rescue system before the Pi restarts, so the Pi starts the fresh image.

The rescue system is the Raspberry Pi kernel and one static program ([cmd/rescue-init](cmd/rescue-init/main.go)).
There is no dnsmasq: your router keeps doing DHCP, and the bootloader setting `TFTP_IP` tells the Pi
where to find `testbench`.

## Set up the computer

The computer and the Pi must be on the same network, the Pi by cable.
You need Go and [just](https://just.systems).

```sh
just build
```

The bootloader only uses port 69. On macOS this works as a normal user, but allow incoming
connections if the firewall asks. On Linux, run this after every build:

```sh
sudo setcap cap_net_bind_service=+ep bin/testbench
```

To download pull request and branch builds, log in with `gh auth login` or set `GH_TOKEN`.
Releases of public repositories need no login.

## Set up the Raspberry Pi (once)

Give the computer a fixed address in your router, because the bootloader of the Pi stores it. The
address of the Pi may change. Start the Pi with Raspberry Pi OS, connected by cable and with SSH
turned on, then run:

```sh
bin/testbench setup --device pi@raspberrypi.local --target rpi4 \
    --variant tedge-raspios-arm64-tryboot \
    --image thin-edge/tedge-rugix-image@release
```

This shows which device it found and asks before it changes anything. Then it

1. stores the bootloader settings: network first, then SD card, and the address of your computer
2. restarts the Pi and replaces **everything on its SD card** with the image
3. waits for the new system and adds the Pi as `rpi4` to the [list of targets](#the-list-of-targets).

SSH may ask for the password of the Pi twice. The user needs `sudo` without a password.

- Without `--image`, only the settings change and the SD card stays as it is.
- Without `--target`, `setup` makes up a name.
- If the address of your computer changes, run `setup --target rpi4` again. This needs a system on the
  Pi that can change the bootloader settings, such as Raspberry Pi OS.
- `--image-user NAME` sets the user for the new image, if it is not root.

`testbench` logs in to the image under test without a password prompt. Every flash gives
the Pi a new SSH fingerprint, so `testbench` ignores it. It also removes the old one from your
`known_hosts` file, for the addresses of the Pi, its host name and `HOSTNAME.local`. That way you can
log in by hand without a warning. The previous file is kept as `known_hosts.old`.

- meta-tedge images accept root without a password.
- tedge-rugix-image releases accept the SSH keys of the thin-edge.io maintainers on GitHub.
- A user other than root needs `sudo` without a password.

<details>
<summary>Changing the bootloader settings by hand</summary>

Run `sudo -E rpi-eeprom-config --edit` on the Pi, set these values and restart:

```ini
BOOT_ORDER=0xf12
# The address of the computer that runs testbench
TFTP_IP=192.168.1.10
BOOT_WATCHDOG_TIMEOUT=120
```

Then run `testbench setup` without `--image` to check and save them, or give `--serial` and `--device`
to every command.

</details>

## Simulated devices

Without a board at hand, test on a virtual machine. It starts from an unchanged image, so the image has to
start through UEFI, like the `efi` images of tedge-rugix-image. Images for a Raspberry Pi don't.

Install QEMU first: `brew install qemu`, or on Debian and Ubuntu
`sudo apt install qemu-utils qemu-system-arm qemu-efi-aarch64` (for amd64: `qemu-system-x86 ovmf`).

```sh
bin/testbench setup --qemu arm64 --target sim \
    --variant tedge-debian-13-efi-arm64 \
    --image thin-edge/tedge-rugix-image@release
```

After this, `flash` and `test` work with `--target sim` as with a real device.

- Use the architecture of your computer: `arm64` on a Mac with Apple silicon, `amd64` on most others. Then the
  device runs at almost full speed. The other one works, but is many times slower. On Linux, your user needs
  access to `/dev/kvm`.
- An `amd64` device has only one processor core. With more (`--qemu-cpus`), its UEFI firmware rarely hangs at
  a restart, and the test then fails although the image is fine. A device that exists already keeps its
  number: change `cpus` in `targets.yaml`, then stop and start it.
- The device goes on running after a command. `bin/testbench stop sim` shuts it down and
  `bin/testbench start sim` starts it again, for example after a restart of your computer.
- Root can log in with your own SSH keys (`~/.ssh/id_*.pub` and the ones in your SSH agent). `start` shows the
  command. They are handed over when the device starts, which needs systemd 252 or newer in the image.
- The network of the device is private: it reaches your computer and the internet, but only its SSH port
  can be reached, and only from your computer.
- Its files are in `build/qemu/SERIAL`. `console.log` shows why a system doesn't start. The disk builds on the
  unpacked image, so after `just clean-images` the device needs a new flash.
- To remove it, stop it and delete its entry in `targets.yaml` and its directory.

A simulated device doesn't test what belongs to the board: its bootloader, tryboot and the hardware watchdog.

## The list of targets

`targets.yaml` holds all devices. `flash` and `test` take one with `--target NAME`. Without it, they
take the only device that is set up, and stop if there are several.

```yaml
targets:
  rpi4:
    model: Raspberry Pi 4 Model B Rev 1.4
    serial: 10000000abcdef01
    address: 192.168.1.20
    host: 192.168.1.10                       # where the bootloader looks for testbench
    variant: tedge-raspios-arm64-tryboot     # default for --variant
    info:                                    # as discover saw it last
      memory: 4 GB
      os: Debian GNU/Linux 13 (trixie)
```

You can rename devices and change values in the file. Git ignores it.

```sh
bin/testbench discover       # search the network, add new devices, update the addresses of known ones
bin/testbench targets        # show the list
bin/testbench targets rpi4   # show everything about one device
```

A new device gets its host name. If that is a default such as `raspberrypi`, it is named after its model
and MAC address, for example `rpi4-dca632000001`. The name stays when another
image changes the host name.

`discover` tries an SSH login as root (or `--user`) at **every address** of your network that answers on
port 22. It uses your SSH keys, never a password, and only reads from the devices. Other computers may
log the failed login. Use it only in a network where that is fine, or limit it with `--network
192.168.1.20/32`. It needs devices with a serial number in the device tree, like most Arm boards. Run
`setup --target NAME` before you flash a new device, otherwise it does not start from the network.

**Network start:** some systems can't show the settings of the bootloader, so the list may say "not set up"
for a device that is. This corrects itself after the first successful flash.

**Changed addresses:** the serial number identifies a device. If it does not answer at the saved address,
or another device answers there, `testbench` searches the network the same way and saves the new address.
This also works during a test, when a device is away for more than 90 seconds after a restart. A new
system can get another address, even on the same device.

## Run the tests

```sh
bin/testbench test \
    --variant tedge-raspios-arm64-tryboot \
    --image thin-edge/tedge-rugix-image@release \
    --bundle thin-edge/tedge-rugix-image@pr:45
```

This updates from the latest release to the build of pull request 45. The exit code is 0 if all
scenarios pass.

To save time while trying things out, add `--no-flash`. It tests the system that is on the SD card
now, from the slot that is active, and doesn't use `--image`. Leftovers of earlier tests can change
the result, so don't use it for a final check.

| Scenario | What happens | Passes if |
| --- | --- | --- |
| `update` | Installs the bundle, then restarts once more | The other slot is active, also after the extra restart |
| `rollback` | Sets a cloud address that does not exist, then installs the bundle | The new slot was started, its health check failed, and the old slot is active again |
| `power-cut` | Cuts the power when the device has downloaded half of the bundle, and switches it on again | The device starts from the old slot, and the update works, at the latest when it is sent again |
| `no-kernel` | Erases the start of the boot partition of the new slot after the install, just before the restart | The device goes back to the old slot by itself, the update fails, and a second one works |
| `no-system` | The same with the system partition, so the kernel starts but finds no file system | As above |

The last three need a [simulated device](#simulated-devices) and thin-edge.io, and only run if you name them.
None of them depends on timing:

- `power-cut`: the server stops at exactly half of the bundle and waits 5 seconds before the cut.
- `no-kernel` and `no-system`: QEMU switches the device off when it restarts. `testbench` changes the disk while
  the device is off. This only works with Rugix images that start with GRUB.
- If the device does not come back within 5 minutes, `testbench` switches it off and on. The scenario fails
  then, even if the device comes back, because in the field someone would have to do the same.
- `no-system` fails with the Debian images of tedge-rugix-image up to release 20261208.1734. Without a root file
  system, they wait in a shell of the initramfs. Newer builds restart instead
  ([fix](https://github.com/thin-edge/tedge-rugix-image/pull/95)).

Images with tiny-edge instead of thin-edge.io work too, and need no connection to Cumulocity.
`testbench` runs the handler script that `firmware.handler` in `/etc/tiny-edge/tiny-edge.conf` names, for
example `firmware-rauc`, with the steps that tiny-edge would use:

| Scenario | What happens | Passes if |
| --- | --- | --- |
| `update` | `check`, `install`, restart, `verify`, `commit`, then 5 more restarts | The other slot stays active |
| `rollback` | `check`, `install`, restart, `rollback`, restart | The old slot is active again |
| `fallback` | `check`, `install`, then restarts without a `commit` | The bootloader goes back to the old slot within 5 restarts |

This tests the image, the bundle and the bootloader, but not the update through tiny-edge itself.
`fallback` only runs if you name it.

With thin-edge.io, `rollback` takes at least 5 to 10 minutes, because the images retry their health check that long.

### Updates from Cumulocity

With `--cloud`, the update takes the same way as in production, for images with thin-edge.io and with
tiny-edge. This tests the agents too:

1. `testbench` uploads the bundle to your tenant.
2. It registers the device and connects it.
3. It creates a firmware operation and waits until the agent reports the end of it.
4. It checks the active slot and what Cumulocity shows, and that the slot stays after a restart.

| Scenario | What goes wrong | Passes if |
| --- | --- | --- |
| `damaged` | The bundle has a wrong byte in every 4 KiB, but a valid signature. | The operation fails and the device never leaves the old slot. |
| `unreachable` | The new slot looks for Cumulocity at an address that does not exist. | The new slot runs, the device goes back to the old slot by itself, and the operation fails. |
| `update` | Nothing. | The new slot stays and Cumulocity shows the new version. |

All three use the same image and bundle, and nothing depends on timing. For `unreachable`, `testbench`
changes the address before the update. The running agent reads it only when it starts, so the change
takes effect in the new slot. Once the device is back in the old slot, `testbench` sets the right address
again, and the agent can report the failure.

```sh
set-session        # go-c8y-cli, or set C8Y_HOST, C8Y_USER and C8Y_PASSWORD
bin/testbench test --cloud --image FILE --bundle FILE          # all three
bin/testbench test --cloud --image FILE --bundle FILE update   # only one
```

`unreachable` takes the longest, because the agents wait for a while before they give up: tiny-edge
15 minutes, thin-edge.io 5 to 10 minutes. The time limit for each scenario is one hour.

- The tenant needs the Cumulocity certificate authority, and your user the rights to register devices,
  create operations and upload files.
- The device stays in your tenant, thin-edge.io as `testbench-SERIAL` and tiny-edge under its own id. The
  uploaded bundle is deleted at the end.
- Firmware operations that an interrupted test left open are set to failed first. Other operations are
  not touched.
- `--no-upload` saves the upload: the device gets the address of your computer instead.
- tiny-edge refuses the version that it already runs, so image and bundle need different versions.
  `testbench` reads the version from RAUC bundles. For others, set `--bundle-version`.
- `damaged` also passes if updates never work on the device, so look at it together with
  `update`.
- None of these scenarios has run on a tenant or a real device yet.

### Images and bundles

`--image` and `--bundle` take a local file or a GitHub source:

| Source | Takes |
| --- | --- |
| `OWNER/REPO@release` | the latest release |
| `OWNER/REPO@release:TAG` | a certain release |
| `OWNER/REPO@pr:NUMBER` | the build of the newest commit of a pull request |
| `OWNER/REPO@branch:NAME` | the newest build of a branch |
| `OWNER/REPO@run:ID` | a certain workflow run |

`--variant` chooses the file. For a Raspberry Pi 4 or 5:

| Repository | Variant |
| --- | --- |
| tedge-rugix-image | `tedge-raspios-arm64-tryboot` |
| meta-tedge | `core-image-tedge-rugix_raspberrypi-armv8`, `core-image-tedge-rauc_raspberrypi-armv8` or `core-image-tedge-mender_raspberrypi-armv8` |

- Don't use `tedge-raspios-arm64-tryboot-pi4`, not even on a Raspberry Pi 4. It carries a bootloader
  update, which could overwrite the settings above.
- meta-tedge has no release with images, so use `@branch:scarthgap` or `@pr:NUMBER`.
  Its pull requests are only built after a maintainer comments `/test`.
- RAUC checks signatures. meta-tedge signs pull request builds with the development key and can sign
  branch builds with the release key. Take image and bundle from the same pull request, otherwise the
  device may refuse the bundle.
- A pull request build is somebody else's code running as root in your network. Look at the
  change before you test a pull request from a fork.

`bin/testbench fetch` only downloads and prints the paths.

### Disk space

One version of an image takes about 4 GB: the download, the unpacked image and the bundle. `testbench` deletes
the ones that were not used for the longest time, before it downloads or unpacks something and before each
flash or test. It keeps these limits, and 0 switches one off:

| Option | Default | Meaning |
| --- | --- | --- |
| `--max-cache` | 40 | GB that `build/downloads` and `build/images` may use together |
| `--min-free` | 5 | GB that stay free on the disk |

- It never deletes what a running `testbench` uses, or the unpacked image that a simulated device needs. If
  that alone is over a limit, it says so and goes on.
- Your own image and bundle files are never deleted.
- It only knows the simulated devices in `build/qemu` of the directory where it runs. Don't share
  `--cache-dir` between directories with simulated devices.

## When the Pi hangs

- **The Pi restarts by itself:** nothing to do. It asks `testbench` first at every start, so the next
  flash works even if the SD card is broken.
- **The Pi is on but doesn't answer:** run `testbench flash --no-reboot ...` and unplug the Pi for a moment.

The first case needs a hardware watchdog in the image. The Raspberry Pi OS images of
tedge-rugix-image turn it on (`RuntimeWatchdogSec=1m`). The meta-tedge images don't, so there a
hanging update needs a hand on the plug.

## Safety

- `discover` only adds devices to the list. `flash` and `test` never pick a device by themselves that is
  not set up.
- `testbench` compares the serial number over SSH before it restarts a device, and the rescue system
  gets a job only for that serial number.
- The image and bundle are served without a password while `testbench` runs. Use a network you trust.

## What to check first

These points have not been checked yet:

1. **The bootloader moves on quickly after "file not found".** If every start takes 30 seconds or
   more longer than before, it waits for a timeout instead.
2. **Rugix updates still switch slots on a Raspberry Pi 5.** On a Raspberry Pi 4 they do. Rugix starts
   the new slot with a one-time flag (tryboot), and trying the network first must not use up that flag.
   If it does, `update` fails with "Partition swap did not occur". Then set `BOOT_ORDER=0xf21`
   (SD card first), and testbench has to request the network start for one restart with
   `vcmailbox 0x0003808b 4 4 0xf12`, which it can't do yet.
3. **The RAUC and Mender images start on a Raspberry Pi 5.** They use U-Boot, and the
   documentation of meta-tedge only names the Raspberry Pi 3 and 4.

Start with the Rugix image.

## Development

```sh
just test            # unit tests
just test-emulator   # flashes an emulated SD card, about a minute, Linux with QEMU only
```

## License

[Apache 2.0](LICENSE)
