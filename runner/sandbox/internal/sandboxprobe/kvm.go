//go:build runnerhost && linux

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	kvmGetAPIVersion      = 0xae00
	kvmCreateVM           = 0xae01
	kvmGetVCPUMmapSize    = 0xae04
	kvmCreateVCPU         = 0xae41
	kvmSetMemoryRegion    = 0x4020ae46
	kvmRun                = 0xae80
	kvmSetRegs            = 0x4090ae82
	kvmGetSpecialRegs     = 0x8138ae83
	kvmSetSpecialRegs     = 0x4138ae84
	kvmSetOneReg          = 0x4010aeac
	kvmARMVCPUInit        = 0x4020aeae
	kvmARMPreferredTarget = 0x8020aeaf
	kvmARM64PC            = 0x6030000000100040

	// ARM runs a store to an unmapped address to give control back to
	// userspace. A WFI, unlike x86 HLT, does not cause a userspace exit.
	armCodeAddress = 0x40000000
	armMMIOAddress = 0x40010000
	kvmExitHLT     = 5
	kvmExitMMIO    = 6
)

type memoryRegion struct {
	slot, flags   uint32
	address, size uint64
	userspace     uint64
}

func kvm(socket string) error {
	// KVM expects the vCPU ioctls on the thread that created the vCPU.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	fd, err := unix.Open("/dev/kvm", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open /dev/kvm: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	version, err := unix.IoctlRetInt(fd, kvmGetAPIVersion)
	if err != nil || version != 12 {
		return fmt.Errorf("KVM_GET_API_VERSION returned %d (%v)", version, err)
	}
	vm, err := unix.IoctlRetInt(fd, kvmCreateVM)
	if err != nil {
		return fmt.Errorf("KVM_CREATE_VM: %w", err)
	}
	defer func() { _ = unix.Close(vm) }()

	page, err := unix.Mmap(-1, 0, os.Getpagesize(), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Munmap(page) }()
	var addr uint64
	switch runtime.GOARCH {
	case "amd64":
		page[0] = 0xf4 // hlt
		if socket != "" {
			// inc word [0x100]; hlt; jmp to the first instruction.
			copy(page, []byte{0xff, 0x06, 0x00, 0x01, 0xf4, 0xeb, 0xf9})
		}
	case "arm64":
		addr = armCodeAddress
		binary.LittleEndian.PutUint32(page, 0xd2a80020)     // movz x0, #0x4001, lsl #16
		binary.LittleEndian.PutUint32(page[4:], 0xb900001f) // str wzr, [x0]
		if socket != "" {
			code := []uint32{
				0x10000801, // adr x1, 0x100
				0xb9400022, // ldr w2, [x1]
				0x11000442, // add w2, w2, #1
				0xb9000022, // str w2, [x1]
				0xd2a80020, // movz x0, #0x4001, lsl #16
				0xb900001f, // str wzr, [x0]
				0x17fffffa, // b to the first instruction
			}
			for i, instruction := range code {
				binary.LittleEndian.PutUint32(page[4*i:], instruction)
			}
		}
	default:
		return fmt.Errorf("KVM probe has no guest code for %s", runtime.GOARCH)
	}
	region := memoryRegion{
		slot:      0,
		flags:     0,
		address:   addr,
		size:      uint64(len(page)),
		userspace: uint64(uintptr(unsafe.Pointer(&page[0]))),
	}
	if err := kvmStruct(vm, kvmSetMemoryRegion, &region); err != nil {
		return fmt.Errorf("KVM_SET_USER_MEMORY_REGION: %w", err)
	}
	vcpu, err := unix.IoctlRetInt(vm, kvmCreateVCPU)
	if err != nil {
		return fmt.Errorf("KVM_CREATE_VCPU: %w", err)
	}
	defer func() { _ = unix.Close(vcpu) }()
	if err := setupVCPU(vm, vcpu); err != nil {
		return err
	}
	size, err := unix.IoctlRetInt(fd, kvmGetVCPUMmapSize)
	if err != nil || size < 53 {
		return fmt.Errorf("KVM_GET_VCPU_MMAP_SIZE returned %d (%v)", size, err)
	}
	run, err := unix.Mmap(vcpu, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Munmap(run) }()
	if socket != "" {
		return serveGuest(socket, vcpu, run, page)
	}
	exit, err := runGuest(vcpu, run)
	if err == nil {
		fmt.Println(exit)
	}
	return err
}

func serveGuest(socket string, vcpu int, run, page []byte) error {
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		_, err = runGuest(vcpu, run)
		if err == nil {
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			_, err = fmt.Fprintln(conn, binary.LittleEndian.Uint16(page[0x100:]))
		}
		_ = conn.Close()
		if err != nil {
			return err
		}
	}
}

func runGuest(vcpu int, run []byte) (string, error) {
	// A process-level deadline also handles a guest which never exits.
	timer := time.AfterFunc(5*time.Second, func() {
		fmt.Fprintln(os.Stderr, "probe: KVM_RUN timed out")
		os.Exit(1)
	})
	var runErr error
	for {
		runErr = unix.IoctlSetInt(vcpu, kvmRun, 0)
		if !errors.Is(runErr, unix.EINTR) {
			break
		}
	}
	timer.Stop()
	if runErr != nil {
		return "", fmt.Errorf("KVM_RUN: %w", runErr)
	}
	exit := binary.NativeEndian.Uint32(run[8:])
	switch {
	case runtime.GOARCH == "amd64" && exit == kvmExitHLT:
		return "KVM_EXIT_HLT", nil
	case runtime.GOARCH == "arm64" && exit == kvmExitMMIO &&
		binary.NativeEndian.Uint64(run[32:]) == armMMIOAddress &&
		binary.NativeEndian.Uint32(run[48:]) == 4 && run[52] == 1:
		return "KVM_EXIT_MMIO", nil
	default:
		return "", fmt.Errorf("unexpected KVM exit %d", exit)
	}
}

// KVM's x86 special registers begin with the CS base and have the CS
// selector at offset 12. Preserve the remaining reset state.
func setupVCPU(vm, vcpu int) error {
	if runtime.GOARCH == "amd64" {
		var special [312]byte
		if err := kvmStruct(vcpu, kvmGetSpecialRegs, &special); err != nil {
			return fmt.Errorf("KVM_GET_SREGS: %w", err)
		}
		clear(special[:8])
		clear(special[12:14])
		if err := kvmStruct(vcpu, kvmSetSpecialRegs, &special); err != nil {
			return fmt.Errorf("KVM_SET_SREGS: %w", err)
		}
		var regs [18]uint64
		regs[17] = 2 // RFLAGS bit 1 is reserved and always set.
		if err := kvmStruct(vcpu, kvmSetRegs, &regs); err != nil {
			return fmt.Errorf("KVM_SET_REGS: %w", err)
		}
		return nil
	}
	var init [8]uint32
	if err := kvmStruct(vm, kvmARMPreferredTarget, &init); err != nil {
		return fmt.Errorf("KVM_ARM_PREFERRED_TARGET: %w", err)
	}
	if err := kvmStruct(vcpu, kvmARMVCPUInit, &init); err != nil {
		return fmt.Errorf("KVM_ARM_VCPU_INIT: %w", err)
	}
	pc := uint64(armCodeAddress)
	var pin runtime.Pinner
	pin.Pin(&pc)
	defer pin.Unpin()
	reg := [2]uint64{kvmARM64PC, uint64(uintptr(unsafe.Pointer(&pc)))}
	err := kvmStruct(vcpu, kvmSetOneReg, &reg)
	if err != nil {
		return fmt.Errorf("KVM_SET_ONE_REG (PC): %w", err)
	}
	return nil
}

// Requests and layouts mirror the Linux KVM userspace ABI.
func kvmStruct[T any](fd int, request uintptr, arg *T) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, uintptr(unsafe.Pointer(arg)))
	if errno != 0 {
		return errno
	}
	return nil
}
