#!/bin/sh
# Flashes an SD card in an emulated Raspberry Pi 3 and checks the result. QEMU has no Raspberry Pi 5,
# so the kernel and the network adapter differ, but the rescue system, the SD card path and the host
# side are the real ones. The bootloader is played by curl.
#
# Needs qemu-system-aarch64, fdtput (device-tree-compiler), cpio, xz and dpkg-deb.
set -eu
cd "$(dirname "$0")/.."
SERIAL=abcdef0123456789
HTTP=18069
TFTP=16969
FIRMWARE=https://raw.githubusercontent.com/raspberrypi/firmware/6f0881cba8bea8ec24956a5718714730e9936ec5
CACHE=build/emulator
WORK=$(mktemp -d)
HOST_PID=
PI_PID=
cleanup() {
    kill $HOST_PID $PI_PID 2>/dev/null || true
    rm -rf "$WORK"
}
trap cleanup EXIT

mkdir -p "$CACHE" "$WORK/bin"
for f in kernel8.img bcm2710-rpi-3-b.dtb; do
    [ -f "$CACHE/$f" ] || curl -sSf -o "$CACHE/$f" "$FIRMWARE/boot/$f"
done
# The network adapter of the emulator needs a module, unlike the one of a Raspberry Pi 5. A small
# extra initramfs loads it, sets the address that the kernel would get by DHCP and starts /init.
if [ ! -f "$CACHE/net.cpio.gz" ]; then
    mkdir -p "$WORK/net/emu"
    curl -sSf -o "$WORK/busybox.deb" http://ports.ubuntu.com/ubuntu-ports/pool/main/b/busybox/busybox-static_1.36.1-6ubuntu3_arm64.deb
    dpkg-deb -x "$WORK/busybox.deb" "$WORK/busybox"
    cp "$(find "$WORK/busybox" -name busybox -type f)" "$WORK/net/emu/busybox"
    for m in cdc_ether rndis_host; do
        curl -sSf "$FIRMWARE/modules/6.18.50-v8+/kernel/drivers/net/usb/$m.ko.xz" | xz -d >"$WORK/net/emu/$m.ko"
    done
    cat >"$WORK/net/emu/init" <<'EOF'
#!/emu/busybox sh
/emu/busybox insmod /emu/cdc_ether.ko
/emu/busybox insmod /emu/rndis_host.ko
for _ in 1 2 3 4 5 6 7 8 9 10; do
    /emu/busybox ifconfig eth0 10.0.2.15 netmask 255.255.255.0 up && break
    /emu/busybox sleep 1
done
# The console log only shows kernel messages, so the output of /init goes there too.
/emu/busybox mknod /dev/kmsg c 1 11
exec /init >/dev/kmsg 2>&1
EOF
    chmod +x "$WORK/net/emu/init"
    (cd "$WORK/net" && find emu | cpio -o -H newc --quiet) | gzip >"$CACHE/net.cpio.gz"
fi

# The real firmware adds the serial number to the device tree.
cp "$CACHE/bcm2710-rpi-3-b.dtb" "$WORK/pi.dtb"
fdtput -t s "$WORK/pi.dtb" / serial-number "$SERIAL"

# Image: data, a gap of zeros, data, and a size that is no multiple of the chunk size.
{ head -c 1200000 /dev/urandom; head -c 4000000 /dev/zero; head -c 400256 /dev/urandom; } >"$WORK/image.img"
gzip -1 -k "$WORK/image.img"
IMAGE_SIZE=$(wc -c <"$WORK/image.img")
# Card: the first chunk is already right, everything else holds old data.
head -c 67108864 /dev/urandom >"$WORK/card.img"
head -c 1048576 "$WORK/image.img" | dd of="$WORK/card.img" conv=notrunc status=none

# Stands in for the device: first with Raspberry Pi OS, then with the flashed image.
cat >"$WORK/bin/ssh" <<EOF
#!/bin/sh
script=\$(cat)
case "\$script" in
    *"rpi-eeprom-config --apply"*) echo "\$*" >"$WORK/applied"; echo "\$script" >>"$WORK/applied" ;;
    *eth0*) printf 'Raspberry Pi 4 Model B\n%s\nboot-1\n127.0.0.1\nBOOT_ORDER=0xf41\n' "$SERIAL" ;;
    *) printf '%s\nboot-2\nA\n' "$SERIAL" ;;
esac
EOF
chmod +x "$WORK/bin/ssh"

HOME="$WORK" PATH="$WORK/bin:$PATH" bin/testbench setup --yes --image "$WORK/image.img.gz" --device pi@localhost --target emulated --targets-file "$WORK/targets.yaml" \
    --host-ip 10.0.2.2 --http-port "$HTTP" --tftp-port "$TFTP" --cache-dir "$WORK/cache" --flash-timeout 3m &
HOST_PID=$!

fetch() { curl -sSf --max-time 10 "tftp://127.0.0.1:$TFTP/23456789/$1" -o "$WORK/$1"; }
tries=0
until fetch cmdline.txt 2>/dev/null; do
    tries=$((tries + 1))
    [ "$tries" -lt 50 ] || { echo "the host does not offer the rescue system" >&2; exit 1; }
    sleep 0.2
done
fetch rescue.cpio.gz
cat "$CACHE/net.cpio.gz" "$WORK/rescue.cpio.gz" >"$WORK/initrd"

# Linux calls a USB adapter usb0 instead of eth0 if its MAC address is a locally administered one, which
# is the default of newer QEMU versions.
#
# QEMU resets the board as soon as a program opens the watchdog, instead of counting down, so the
# driver is left out. The driver also restarts the board, so the emulator is stopped from here.
qemu-system-aarch64 -M raspi3b -display none -serial stdio \
    -kernel "$CACHE/kernel8.img" -dtb "$WORK/pi.dtb" -initrd "$WORK/initrd" \
    -append "$(cat "$WORK/cmdline.txt") earlycon=pl011,mmio32,0x3f201000 keep_bootcon console=tty1 printk.devkmsg=on initcall_blacklist=bcm2835_wdt_driver_init rdinit=/emu/init dwc_otg.fiq_enable=0 dwc_otg.fiq_fsm_enable=0" \
    -drive "file=$WORK/card.img,format=raw,if=sd" -netdev user,id=net -device usb-net,netdev=net,mac=40:54:00:12:34:57 \
    </dev/null >"$CACHE/console.log" 2>&1 &
PI_PID=$!

wait "$HOST_PID" || { echo "testbench failed, see $CACHE/console.log" >&2; exit 1; }
kill "$PI_PID"
wait "$PI_PID" || true
if curl -s --max-time 2 "tftp://127.0.0.1:$TFTP/config.txt" >/dev/null; then
    echo "the rescue system is still offered" >&2
    exit 1
fi
cmp -n "$IMAGE_SIZE" "$WORK/image.img" "$WORK/card.img"
# The start of the space behind the image must be empty.
tail -c "+$((IMAGE_SIZE + 1))" "$WORK/card.img" | head -c 16777216 | tr -d '\0' | wc -c | grep -qx ' *0'
grep -q pi@localhost "$WORK/applied"
grep -q '^TFTP_IP=10.0.2.2$' "$WORK/applied"
bin/testbench targets --targets-file "$WORK/targets.yaml" | grep -Eq '^emulated .* root@127.0.0.1 +from 10.0.2.2$'
bin/testbench targets --targets-file "$WORK/targets.yaml" emulated | grep -q " $SERIAL\$"
echo "emulator test passed"
