//go:build linux

package api

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Alia5/VIIPER/usbip"
)

const (
	vhciPath       = "/sys/devices/platform/vhci_hcd.0"
	vhciPortFree   = 4 // VDEV_ST_NULL
	usbSpeedSuper  = 5
	importReplyLen = 312
	attachTimeout  = 5 * time.Second
)

func attachLocalhostClientImpl(ctx context.Context, deviceExportMeta *usbip.ExportMeta, usbipServerPort uint16, _ bool, logger *slog.Logger) error {
	logger.Info("Auto-attaching localhost client", "busID", deviceExportMeta.BusID, "deviceID", deviceExportMeta.DevID)

	ctx, cancel := context.WithTimeout(ctx, attachTimeout)
	defer cancel()
	port, err := attachVHCI(ctx, deviceExportMeta, usbipServerPort)
	if err != nil {
		logger.Error("Failed to attach device", "error", err, "port", usbipServerPort)
		return err
	}
	logger.Debug("Attached device", "vhciPort", port)

	return nil
}

// attachVHCI imports the device and hands the connection to the kernel.
// The usbip tool is not used: it also writes to /run, so it fails without root even if the attach worked.
func attachVHCI(ctx context.Context, meta *usbip.ExportMeta, serverPort uint16) (int, error) {
	attach, err := os.OpenFile(filepath.Join(vhciPath, "attach"), os.O_WRONLY, 0)
	if err != nil {
		return 0, err
	}
	defer attach.Close() //nolint:errcheck

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("localhost", strconv.Itoa(int(serverPort))))
	if err != nil {
		return 0, err
	}
	defer conn.Close() //nolint:errcheck
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return 0, err
		}
	}

	speed, err := requestImport(conn, fmt.Sprintf("%d-%d", meta.BusID, meta.DevID))
	if err != nil {
		return 0, err
	}

	// The kernel takes its own reference to the socket, so both descriptors can be closed afterwards.
	socket, err := conn.(*net.TCPConn).File()
	if err != nil {
		return 0, err
	}
	defer socket.Close() //nolint:errcheck

	for {
		status, err := readVHCIStatus()
		if err != nil {
			return 0, err
		}
		port, err := freeVHCIPort(status, speed)
		if err != nil {
			return 0, err
		}
		_, err = fmt.Fprintf(attach, "%d %d %d %d", port, socket.Fd(), meta.BusID<<16|meta.DevID, speed)
		if errors.Is(err, syscall.EBUSY) && ctx.Err() == nil {
			continue // another client took the port
		}

		return port, err
	}
}

// requestImport performs OP_REQ_IMPORT and returns the speed of the device.
func requestImport(conn io.ReadWriter, busID string) (uint32, error) {
	header := usbip.MgmtHeader{Version: usbip.Version, Command: usbip.OpReqImport}
	if err := header.Write(conn); err != nil {
		return 0, err
	}
	var id [32]byte
	copy(id[:], busID)
	if _, err := conn.Write(id[:]); err != nil {
		return 0, err
	}

	var reply [8]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return 0, fmt.Errorf("read import reply: %w", err)
	}
	if status := binary.BigEndian.Uint32(reply[4:8]); status != 0 {
		return 0, fmt.Errorf("import of %s refused: status %d", busID, status)
	}
	var device [importReplyLen]byte
	if _, err := io.ReadFull(conn, device[:]); err != nil {
		return 0, fmt.Errorf("read imported device: %w", err)
	}

	return binary.BigEndian.Uint32(device[296:300]), nil
}

// readVHCIStatus joins the port tables; every further controller has its own status.N file.
func readVHCIStatus() (string, error) {
	files, err := filepath.Glob(filepath.Join(vhciPath, "status*"))
	if err != nil {
		return "", err
	}
	var status strings.Builder
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		status.Write(content)
	}

	return status.String(), nil
}

// freeVHCIPort returns the first unused port of the hub that fits the speed.
// Lines look like "hs  0000 004 000 00000000 000000 0-0".
func freeVHCIPort(status string, speed uint32) (int, error) {
	hub := "hs"
	if speed >= usbSpeedSuper {
		hub = "ss"
	}
	for line := range strings.Lines(status) {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != hub {
			continue
		}
		state, err := strconv.Atoi(fields[2])
		if err != nil || state != vhciPortFree {
			continue
		}

		return strconv.Atoi(fields[1])
	}

	return 0, fmt.Errorf("no free vhci_hcd port (%s)", hub)
}

// CheckAutoAttachPrerequisites checks if auto-attach prerequisites are met on Linux.
// Returns true if all requirements are satisfied, false otherwise with helpful log messages.
func CheckAutoAttachPrerequisites(_ bool, logger *slog.Logger) bool {
	attach, err := os.OpenFile(filepath.Join(vhciPath, "attach"), os.O_WRONLY, 0)
	switch {
	case err == nil:
		_ = attach.Close()
		return true
	case errors.Is(err, os.ErrPermission):
		logger.Warn("No permission to attach USB/IP devices")
		logger.Info("Run VIIPER as root or allow your user to write to " + filepath.Join(vhciPath, "attach"))
	case errors.Is(err, os.ErrNotExist):
		logger.Warn("USB/IP kernel module 'vhci-hcd' is not loaded")
		logger.Warn("Auto-attach will not work until the module is loaded")
		logger.Info("To load the module now, run in another terminal:")
		logger.Info("  sudo modprobe vhci-hcd")
		logger.Info("")
		logger.Info("To automatically load at boot:")
		logger.Info("  echo 'vhci-hcd' | sudo tee /etc/modules-load.d/viiper.conf")
	default:
		logger.Warn("Cannot attach USB/IP devices", "error", err)
	}

	return false
}
