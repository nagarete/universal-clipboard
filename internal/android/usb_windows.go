package android

import (
	"errors"
	"io"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const errTimeout = windows.ERROR_SEM_TIMEOUT

var errRefused error = windows.WSAECONNREFUSED

var (
	winusb   = windows.NewLazySystemDLL("winusb.dll")
	cfgmgr32 = windows.NewLazySystemDLL("cfgmgr32.dll")

	procInitialize             = winusb.NewProc("WinUsb_Initialize")
	procFree                   = winusb.NewProc("WinUsb_Free")
	procQueryInterfaceSettings = winusb.NewProc("WinUsb_QueryInterfaceSettings")
	procQueryPipe              = winusb.NewProc("WinUsb_QueryPipe")
	procSetPipePolicy          = winusb.NewProc("WinUsb_SetPipePolicy")
	procReadPipe               = winusb.NewProc("WinUsb_ReadPipe")
	procWritePipe              = winusb.NewProc("WinUsb_WritePipe")
	procAbortPipe              = winusb.NewProc("WinUsb_AbortPipe")

	procLocateDevNode = cfgmgr32.NewProc("CM_Locate_DevNodeW")
	procGetParent     = cfgmgr32.NewProc("CM_Get_Parent")
	procGetDeviceID   = cfgmgr32.NewProc("CM_Get_Device_IDW")
)

// Recent Android versions ask Windows for WinUSB on the debugging interface
// through Microsoft OS descriptors. Google's USB driver and most OEM
// drivers also use WinUSB. All of them register this interface class.
var adbInterfaceClass = windows.GUID{Data1: 0xf72fe0d4, Data2: 0xcbcb, Data3: 0x407d, Data4: [8]byte{0x88, 0x14, 0x9e, 0xd6, 0x73, 0xd0, 0xdd, 0x6b}}

// Endpoints are read when the interface opens, without claiming it here.
type usbInterface struct {
	path       string
	in, out    uint32
	packetSize int
}

func usbDevices(string) []device {
	paths, err := windows.CM_Get_Device_Interface_List("", &adbInterfaceClass, windows.CM_GET_DEVICE_INTERFACE_LIST_PRESENT)
	if err != nil {
		return nil
	}
	var list []device
	for _, path := range paths {
		if path != "" {
			list = append(list, device{transport: usbSerial(path), state: "device", usb: &usbInterface{path: path}})
		}
	}
	return list
}

// instanceID turns \\?\USB#VID_18D1&PID_4EE7&MI_01#7&1&0&0001#{guid} into
// the device instance ID USB\VID_18D1&PID_4EE7&MI_01\7&1&0&0001.
func instanceID(path string) string {
	id := strings.TrimPrefix(path, `\\?\`)
	if i := strings.LastIndex(id, "#{"); i >= 0 {
		id = id[:i]
	}
	return strings.ReplaceAll(id, "#", `\`)
}

// A USB device's instance ID ends in its serial. The debugging interface
// of a composite phone has its own ID, so read its parent's. Interface
// paths can be lowercase, so read IDs from the device tree.
func usbSerial(path string) string {
	name, err := windows.UTF16PtrFromString(instanceID(path))
	if err != nil {
		return ""
	}
	var node uint32
	if r, _, _ := procLocateDevNode.Call(uintptr(unsafe.Pointer(&node)), uintptr(unsafe.Pointer(name)), 0); r != 0 {
		return ""
	}
	id := deviceID(node)
	if strings.Contains(strings.ToUpper(id), "&MI_") {
		var parent uint32
		if r, _, _ := procGetParent.Call(uintptr(unsafe.Pointer(&parent)), uintptr(node), 0); r != 0 {
			return ""
		}
		id = deviceID(parent)
	}
	return serialFromID(id)
}

func deviceID(node uint32) string {
	buf := make([]uint16, 256)
	if r, _, _ := procGetDeviceID.Call(uintptr(node), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0); r != 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}

// Windows makes up an ID containing & for a device without a serial.
func serialFromID(id string) string {
	serial := id[strings.LastIndex(id, `\`)+1:]
	if serial == "" || strings.Contains(serial, "&") {
		return ""
	}
	return serial
}

type usbConn struct {
	*usbInterface
	file   windows.Handle
	handle uintptr
	bulk   func(uint32, []byte, uint32) (int, error)
	done   chan struct{}
	once   sync.Once
	// Transfers hold a read lock so Close frees WinUSB only after them.
	mu sync.RWMutex
}

// usbInterfaceDescriptor and pipeInformation match USB_INTERFACE_DESCRIPTOR
// and WINUSB_PIPE_INFORMATION.
type usbInterfaceDescriptor struct {
	length, descriptorType, number, alternate, endpoints uint8
	class, subClass, protocol, name                      uint8
}

type pipeInformation struct {
	pipeType   int32
	id         uint8
	packetSize uint16
	interval   uint8
}

const (
	pipeBulk            = 2
	pipeTransferTimeout = 3
)

func (u *usbInterface) open() (*usbConn, error) {
	path, err := windows.UTF16PtrFromString(u.path)
	if err != nil {
		return nil, err
	}
	f, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OVERLAPPED, 0)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return nil, errors.New("Android USB interface already in use. Stop UClip and adb before pairing again or use --reuse")
	}
	if err != nil {
		return nil, err
	}
	var h uintptr
	if r, _, err := procInitialize.Call(uintptr(f), uintptr(unsafe.Pointer(&h))); r == 0 {
		windows.CloseHandle(f)
		return nil, err
	}
	c := &usbConn{usbInterface: &usbInterface{path: u.path}, file: f, handle: h, done: make(chan struct{})}
	c.bulk = c.pipe
	var desc usbInterfaceDescriptor
	if r, _, err := procQueryInterfaceSettings.Call(h, 0, uintptr(unsafe.Pointer(&desc))); r == 0 {
		c.Close()
		return nil, err
	}
	if desc.class != 0xff || desc.subClass != 0x42 || desc.protocol != 0x01 {
		c.Close()
		return nil, errors.New("not an Android debugging interface")
	}
	for i := range desc.endpoints {
		var pipe pipeInformation
		if r, _, _ := procQueryPipe.Call(h, 0, uintptr(i), uintptr(unsafe.Pointer(&pipe))); r == 0 || pipe.pipeType != pipeBulk {
			continue
		}
		if pipe.id&128 != 0 {
			c.in = uint32(pipe.id)
		} else {
			c.out, c.packetSize = uint32(pipe.id), int(pipe.packetSize)
		}
	}
	if c.in == 0 || c.out == 0 || c.packetSize == 0 {
		c.Close()
		return nil, errors.New("Android debugging interface has no bulk endpoints")
	}
	// A host process exiting does not unplug the cable. Discard old
	// responses before sending CNXN, including any pending AUTH token.
	if err := c.drain(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// pipe makes one synchronous WinUSB transfer. A zero-length write sends a
// zero-length packet.
func (c *usbConn) pipe(endpoint uint32, data []byte, timeout uint32) (int, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	select {
	case <-c.done:
		return 0, io.ErrClosedPipe
	default:
	}
	if r, _, err := procSetPipePolicy.Call(c.handle, uintptr(endpoint), pipeTransferTimeout, 4, uintptr(unsafe.Pointer(&timeout))); r == 0 {
		return 0, err
	}
	var buf *byte
	if len(data) > 0 {
		buf = &data[0]
	}
	proc := procWritePipe
	if endpoint&128 != 0 {
		proc = procReadPipe
	}
	var n uint32
	if r, _, err := proc.Call(c.handle, uintptr(endpoint), uintptr(unsafe.Pointer(buf)), uintptr(len(data)), uintptr(unsafe.Pointer(&n)), 0); r == 0 {
		return int(n), err
	}
	return int(n), nil
}

func (c *usbConn) Close() error {
	c.once.Do(func() {
		close(c.done)
		// A transfer can start between an abort and the lock, so keep
		// aborting until every transfer has returned.
		for !c.mu.TryLock() {
			procAbortPipe.Call(c.handle, uintptr(c.in))
			procAbortPipe.Call(c.handle, uintptr(c.out))
			time.Sleep(10 * time.Millisecond)
		}
		procFree.Call(c.handle)
		windows.CloseHandle(c.file)
		c.mu.Unlock()
	})
	return nil
}
