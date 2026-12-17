package usb_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Alia5/VIIPER/device/dualsense"
	"github.com/Alia5/VIIPER/device/steamdeck"
	"github.com/Alia5/VIIPER/device/xbox360"
	srvusb "github.com/Alia5/VIIPER/internal/server/usb"
	rootusb "github.com/Alia5/VIIPER/usb"
	"github.com/Alia5/VIIPER/usbip"
	"github.com/Alia5/VIIPER/virtualbus"
)

type immediateINDevice struct {
	entered    chan struct{}
	enterOnce  sync.Once
	response   []byte
	descriptor rootusb.Descriptor
}

func newImmediateINDevice(response []byte) *immediateINDevice {
	return &immediateINDevice{
		entered:  make(chan struct{}),
		response: response,
		descriptor: rootusb.Descriptor{
			Device: rootusb.DeviceDescriptor{BNumConfigurations: 1, Speed: 3},
			Interfaces: []rootusb.InterfaceConfig{{
				Descriptor: rootusb.InterfaceDescriptor{BInterfaceNumber: 0, BNumEndpoints: 1},
				Endpoints:  []rootusb.EndpointDescriptor{{BEndpointAddress: 0x81, BMAttributes: 0x03, BInterval: 0xff}},
			}},
		},
	}
}

func (d *immediateINDevice) HandleTransfer(_ context.Context, ep uint32, dir uint32, _ []byte) []byte {
	if dir != usbip.DirIn || ep != 1 {
		return nil
	}
	d.enterOnce.Do(func() { close(d.entered) })
	return d.response
}

func (d *immediateINDevice) GetDescriptor() *rootusb.Descriptor { return &d.descriptor }

func (d *immediateINDevice) GetDeviceSpecificArgs() map[string]any { return nil }

const usbipImportDeviceReplySize = 312

func startAsyncINTestSession(t *testing.T, dev rootusb.Device, busID uint32) (*srvusb.Server, net.Conn) {
	t.Helper()
	server := srvusb.New(srvusb.ServerConfig{
		Addr: "127.0.0.1:0", ConnectionTimeout: time.Hour,
		DisableAutoBusCleanup: true, ManagedTransportLifecycle: true,
	}, slog.Default(), nil)
	bus, err := virtualbus.NewWithBusID(busID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Add(dev); err != nil {
		t.Fatal(err)
	}
	if err := server.AddBus(bus); err != nil {
		t.Fatal(err)
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- server.ListenAndServe() }()
	select {
	case <-server.Ready():
	case <-time.After(time.Second):
		t.Fatal("USB/IP server did not become ready")
	}
	conn, err := net.Dial("tcp", server.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		if err := server.Close(); err != nil {
			t.Errorf("close test server: %v", err)
		}
		select {
		case err := <-serveDone:
			if err != nil {
				t.Errorf("ListenAndServe returned %v", err)
			}
		case <-time.After(time.Second):
			t.Error("test server did not stop")
		}
		if err := server.RemoveBus(busID); err != nil {
			t.Errorf("remove test bus: %v", err)
		}
	})

	meta := bus.GetAllDeviceMetas()[0].Meta
	var request bytes.Buffer
	if err := (&usbip.MgmtHeader{Version: usbip.Version, Command: usbip.OpReqImport}).Write(&request); err != nil {
		t.Fatal(err)
	}
	_, _ = request.Write(meta.USBBusID[:])
	if _, err := conn.Write(request.Bytes()); err != nil {
		t.Fatal(err)
	}
	var reply [8]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		t.Fatal(err)
	}
	if got := binary.BigEndian.Uint16(reply[2:4]); got != usbip.OpRepImport {
		t.Fatalf("reply command = %#x, want OP_REP_IMPORT", got)
	}
	if got := binary.BigEndian.Uint32(reply[4:8]); got != 0 {
		t.Fatalf("reply status = %d, want success", got)
	}
	if _, err := io.CopyN(io.Discard, conn, usbipImportDeviceReplySize); err != nil {
		t.Fatal(err)
	}
	return server, conn
}

func waitForINTransfer(t *testing.T, dev *immediateINDevice) {
	t.Helper()
	select {
	case <-dev.entered:
	case <-time.After(time.Second):
		t.Fatal("async IN worker did not call the device")
	}
}

func assertNoAsyncINResponse(t *testing.T, conn net.Conn) {
	assertNoAsyncINResponseFor(t, conn, 50*time.Millisecond)
}

func assertNoAsyncINResponseFor(t *testing.T, conn net.Conn, wait time.Duration) {
	t.Helper()
	var response [48]byte
	if err := conn.SetReadDeadline(time.Now().Add(wait)); err != nil {
		t.Fatal(err)
	}
	n, err := io.ReadFull(conn, response[:])
	if err == nil || n != 0 {
		t.Fatalf("unexpected async IN response: bytes=%d command=%#x err=%v", n, binary.BigEndian.Uint32(response[:4]), err)
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("waiting for async IN response returned %v, want read timeout", err)
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
}

func assertNoLateAsyncINResponse(t *testing.T, conn net.Conn) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	defer conn.SetReadDeadline(time.Time{})
	var response [48]byte
	n, err := io.ReadFull(conn, response[:])
	if n != 0 || err == nil || (!errors.Is(err, io.EOF) && !isTimeoutError(err)) {
		t.Fatalf("pending async IN produced a late response or unexpected stream result: bytes=%d err=%v", n, err)
	}
}

func TestNoDataAsyncINWaitsForUnlink(t *testing.T) {
	dev := newImmediateINDevice(nil)
	_, conn := startAsyncINTestSession(t, dev, 3051)
	cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: 1, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 8}
	if err := cmd.Write(conn); err != nil {
		t.Fatal(err)
	}
	waitForINTransfer(t, dev)
	assertNoAsyncINResponse(t, conn)

	unlink := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: 2, Dir: usbip.DirIn, Ep: 1}, UnlinkSeqnum: 1}
	if err := unlink.Write(conn); err != nil {
		t.Fatal(err)
	}
	var response [48]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil {
		t.Fatalf("read RET_UNLINK: %v", err)
	}
	if got := binary.BigEndian.Uint32(response[0:4]); got != usbip.RetUnlinkCode {
		t.Fatalf("response command = %#x, want RET_UNLINK", got)
	}
	if got := binary.BigEndian.Uint32(response[4:8]); got != 2 {
		t.Fatalf("RET_UNLINK sequence = %d, want 2", got)
	}
	if got := int32(binary.BigEndian.Uint32(response[20:24])); got != -104 {
		t.Fatalf("RET_UNLINK status = %d, want -ECONNRESET (-104)", got)
	}
	assertNoAsyncINResponse(t, conn)
}

type overlappingINDevice struct {
	entered    chan struct{}
	cancelled  chan struct{}
	descriptor rootusb.Descriptor
}

func newOverlappingINDevice() *overlappingINDevice {
	return &overlappingINDevice{
		entered:   make(chan struct{}, 2),
		cancelled: make(chan struct{}, 2),
		descriptor: rootusb.Descriptor{
			Device: rootusb.DeviceDescriptor{BNumConfigurations: 1, Speed: 3},
			Interfaces: []rootusb.InterfaceConfig{{
				Descriptor: rootusb.InterfaceDescriptor{BInterfaceNumber: 0, BNumEndpoints: 1},
				Endpoints:  []rootusb.EndpointDescriptor{{BEndpointAddress: 0x81, BMAttributes: 0x03, BInterval: 0xff}},
			}},
		},
	}
}

func (d *overlappingINDevice) HandleTransfer(ctx context.Context, ep uint32, dir uint32, _ []byte) []byte {
	if dir != usbip.DirIn || ep != 1 {
		return nil
	}
	d.entered <- struct{}{}
	<-ctx.Done()
	d.cancelled <- struct{}{}
	return nil
}

func (d *overlappingINDevice) GetDescriptor() *rootusb.Descriptor { return &d.descriptor }

func (d *overlappingINDevice) GetDeviceSpecificArgs() map[string]any { return nil }

func TestAsyncINUnlinkCancelsActiveRequest(t *testing.T) {
	dev := newOverlappingINDevice()
	_, conn := startAsyncINTestSession(t, dev, 3061)
	defer conn.Close()

	const requestSeq = uint32(83)
	const unlinkSeq = uint32(93)
	cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: requestSeq, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 8}
	if err := cmd.Write(conn); err != nil {
		t.Fatalf("submit IN sequence %d: %v", requestSeq, err)
	}
	select {
	case <-dev.entered:
	case <-time.After(time.Second):
		t.Fatal("active IN request did not enter HandleTransfer")
	}

	unlink := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: unlinkSeq, Dir: usbip.DirIn, Ep: 1}, UnlinkSeqnum: requestSeq}
	if err := unlink.Write(conn); err != nil {
		t.Fatalf("unlink active IN sequence %d: %v", requestSeq, err)
	}
	var response [48]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil {
		t.Fatalf("read RET_UNLINK: %v", err)
	}
	if got := binary.BigEndian.Uint32(response[0:4]); got != usbip.RetUnlinkCode {
		t.Fatalf("response command = %#x, want RET_UNLINK", got)
	}
	if got := binary.BigEndian.Uint32(response[4:8]); got != unlinkSeq {
		t.Fatalf("RET_UNLINK sequence = %d, want %d", got, unlinkSeq)
	}
	if got := int32(binary.BigEndian.Uint32(response[20:24])); got != -104 {
		t.Fatalf("RET_UNLINK status = %d, want -ECONNRESET (-104)", got)
	}
	select {
	case <-dev.cancelled:
	case <-time.After(time.Second):
		t.Fatal("active IN request did not observe cancellation")
	}
	assertNoAsyncINResponse(t, conn)
}

func TestOverlappingAsyncINRequestsUnlinkIndependently(t *testing.T) {
	dev := newOverlappingINDevice()
	_, conn := startAsyncINTestSession(t, dev, 3058)

	for _, seq := range []uint32{81, 82} {
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 8}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("submit IN sequence %d: %v", seq, err)
		}
	}
	for range 2 {
		select {
		case <-dev.entered:
		case <-time.After(time.Second):
			t.Fatal("overlapping IN request did not enter HandleTransfer before the first was released")
		}
	}

	writeUnlink := func(unlinkSeq, seq uint32) {
		t.Helper()
		unlink := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: seq, Dir: usbip.DirIn, Ep: 1}, UnlinkSeqnum: unlinkSeq}
		if err := unlink.Write(conn); err != nil {
			t.Fatalf("unlink IN sequence %d: %v", unlinkSeq, err)
		}
		var response [48]byte
		if _, err := io.ReadFull(conn, response[:]); err != nil {
			t.Fatalf("read RET_UNLINK for sequence %d: %v", unlinkSeq, err)
		}
		if got := binary.BigEndian.Uint32(response[0:4]); got != usbip.RetUnlinkCode {
			t.Fatalf("response command = %#x, want RET_UNLINK", got)
		}
		if got := binary.BigEndian.Uint32(response[4:8]); got != seq {
			t.Fatalf("RET_UNLINK sequence = %d, want %d", got, seq)
		}
		if got := int32(binary.BigEndian.Uint32(response[20:24])); got != -104 {
			t.Fatalf("RET_UNLINK status = %d, want -ECONNRESET (-104)", got)
		}
		select {
		case <-dev.cancelled:
		case <-time.After(time.Second):
			t.Fatalf("IN sequence %d did not observe cancellation", unlinkSeq)
		}
	}

	writeUnlink(82, 91)
	assertNoAsyncINResponse(t, conn)
	select {
	case <-dev.cancelled:
		t.Fatal("unlinking the fallback request also cancelled the independent active request")
	case <-time.After(20 * time.Millisecond):
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close client connection: %v", err)
	}
	select {
	case <-dev.cancelled:
	case <-time.After(time.Second):
		t.Fatal("active request was not cancelled by stream teardown")
	}
}

type noReplayEndpointINDevice struct {
	mu         sync.Mutex
	calls      map[uint32]int
	timeouts   chan uint32
	descriptor rootusb.Descriptor
}

func newNoReplayEndpointINDevice() *noReplayEndpointINDevice {
	return &noReplayEndpointINDevice{
		calls:    make(map[uint32]int),
		timeouts: make(chan uint32, 64),
		descriptor: rootusb.Descriptor{
			Device: rootusb.DeviceDescriptor{BNumConfigurations: 1, Speed: 3},
			Interfaces: []rootusb.InterfaceConfig{{
				Descriptor: rootusb.InterfaceDescriptor{BInterfaceNumber: 0, BNumEndpoints: 2},
				Endpoints: []rootusb.EndpointDescriptor{
					{BEndpointAddress: 0x81, BMAttributes: 0x03, BInterval: 2},
					{BEndpointAddress: 0x82, BMAttributes: 0x03, BInterval: 2},
				},
			}},
		},
	}
}

func (d *noReplayEndpointINDevice) HandleTransfer(ctx context.Context, ep uint32, dir uint32, _ []byte) []byte {
	if dir != usbip.DirIn || ep < 1 || ep > 2 {
		return nil
	}
	d.mu.Lock()
	d.calls[ep]++
	call := d.calls[ep]
	d.mu.Unlock()
	if call == 1 {
		return []byte{byte(0xa0 + ep)}
	}
	<-ctx.Done()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		select {
		case d.timeouts <- ep:
		default:
		}
	}
	return nil
}

func (d *noReplayEndpointINDevice) GetDescriptor() *rootusb.Descriptor { return &d.descriptor }

func (d *noReplayEndpointINDevice) GetDeviceSpecificArgs() map[string]any { return nil }

func TestAsyncINDoesNotReplayReportsAcrossEndpointTimeouts(t *testing.T) {
	dev := newNoReplayEndpointINDevice()
	_, conn := startAsyncINTestSession(t, dev, 3059)
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	defer conn.SetReadDeadline(time.Time{})

	readPair := func(sequences [2]uint32) map[uint32][]byte {
		t.Helper()
		responses := make(map[uint32][]byte, len(sequences))
		for range sequences {
			var header [48]byte
			if _, err := io.ReadFull(conn, header[:]); err != nil {
				t.Fatalf("read RET_SUBMIT: %v", err)
			}
			if got := binary.BigEndian.Uint32(header[0:4]); got != usbip.RetSubmitCode {
				t.Fatalf("response command = %#x, want RET_SUBMIT", got)
			}
			seq := binary.BigEndian.Uint32(header[4:8])
			if seq != sequences[0] && seq != sequences[1] {
				t.Fatalf("unexpected RET_SUBMIT sequence %d", seq)
			}
			if _, duplicate := responses[seq]; duplicate {
				t.Fatalf("duplicate RET_SUBMIT sequence %d", seq)
			}
			payloadLen := binary.BigEndian.Uint32(header[24:28])
			payload := make([]byte, payloadLen)
			if _, err := io.ReadFull(conn, payload); err != nil {
				t.Fatalf("read RET_SUBMIT sequence %d payload: %v", seq, err)
			}
			responses[seq] = payload
		}
		return responses
	}
	submit := func(seq, ep uint32) {
		t.Helper()
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: ep}, TransferBufferLen: 8}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("submit IN sequence %d on endpoint %d: %v", seq, ep, err)
		}
	}

	submit(101, 1)
	submit(102, 2)
	first := readPair([2]uint32{101, 102})
	if !bytes.Equal(first[101], []byte{0xa1}) || !bytes.Equal(first[102], []byte{0xa2}) {
		t.Fatalf("first endpoint reports = % x / % x, want a1 / a2", first[101], first[102])
	}

	submit(103, 1)
	submit(104, 2)
	timeoutCounts := map[uint32]int{1: 0, 2: 0}
	waitForEndpointTimeouts(t, dev.timeouts, timeoutCounts, 1)
	assertNoAsyncINResponse(t, conn)
	waitForEndpointTimeouts(t, dev.timeouts, timeoutCounts, 2)
	assertNoAsyncINResponse(t, conn)

	for _, unlink := range []usbip.CmdUnlink{
		{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: 201, Dir: usbip.DirIn, Ep: 1}, UnlinkSeqnum: 103},
		{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: 202, Dir: usbip.DirIn, Ep: 2}, UnlinkSeqnum: 104},
	} {
		if err := unlink.Write(conn); err != nil {
			t.Fatalf("unlink pending IN request: %v", err)
		}
	}
	assertAsyncINUnlinkResponses(t, conn, 201, 202)
	assertNoAsyncINResponse(t, conn)
}

func waitForEndpointTimeouts(t *testing.T, timeouts <-chan uint32, counts map[uint32]int, want int) {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for counts[1] < want || counts[2] < want {
		select {
		case ep := <-timeouts:
			if _, ok := counts[ep]; ok {
				counts[ep]++
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %d deadline expirations per endpoint; got %v", want, counts)
		}
	}
}

type largeINDeviceWithoutReplay struct {
	mu         sync.Mutex
	calls      int
	response   []byte
	fresh      chan []byte
	timeouts   chan struct{}
	descriptor rootusb.Descriptor
}

func newLargeINDeviceWithoutReplay() *largeINDeviceWithoutReplay {
	response := make([]byte, 100)
	for i := range response {
		response[i] = byte(i + 1)
	}
	return &largeINDeviceWithoutReplay{
		response: response,
		fresh:    make(chan []byte, 1),
		timeouts: make(chan struct{}, 64),
		descriptor: rootusb.Descriptor{
			Device: rootusb.DeviceDescriptor{BNumConfigurations: 1, Speed: 3},
			Interfaces: []rootusb.InterfaceConfig{{
				Descriptor: rootusb.InterfaceDescriptor{BInterfaceNumber: 0, BNumEndpoints: 1},
				Endpoints:  []rootusb.EndpointDescriptor{{BEndpointAddress: 0x81, BMAttributes: 0x03, BInterval: 2}},
			}},
		},
	}
}

func (d *largeINDeviceWithoutReplay) HandleTransfer(ctx context.Context, ep uint32, dir uint32, _ []byte) []byte {
	if dir != usbip.DirIn || ep != 1 {
		return nil
	}
	d.mu.Lock()
	d.calls++
	call := d.calls
	d.mu.Unlock()
	if call == 1 {
		return append([]byte(nil), d.response...)
	}
	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			select {
			case d.timeouts <- struct{}{}:
			default:
			}
		}
		return nil
	case report := <-d.fresh:
		return report
	}
}

func (d *largeINDeviceWithoutReplay) GetDescriptor() *rootusb.Descriptor { return &d.descriptor }

func (d *largeINDeviceWithoutReplay) GetDeviceSpecificArgs() map[string]any { return nil }

func TestLegacyCustomDeviceLargeINPayloadWithoutIdleReplay(t *testing.T) {
	dev := newLargeINDeviceWithoutReplay()
	_, conn := startAsyncINTestSession(t, dev, 3062)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	defer conn.SetReadDeadline(time.Time{})
	submit := func(seq uint32) {
		t.Helper()
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 128}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("submit legacy IN sequence %d: %v", seq, err)
		}
	}
	readReport := func(seq uint32, want []byte) {
		t.Helper()
		got := readAsyncINResponse(t, conn, seq)
		if len(got) != len(want) || !bytes.Equal(got, want) {
			t.Fatalf("response %d payload mismatch: got %d bytes, want %d", seq, len(got), len(want))
		}
	}

	submit(121)
	readReport(121, dev.response)

	submit(122)
	waitForDeadlineCount(t, dev.timeouts, 1)
	assertNoAsyncINResponse(t, conn)
	waitForDeadlineCount(t, dev.timeouts, 3)
	assertNoAsyncINResponse(t, conn)

	fresh := bytes.Repeat([]byte{0xd7}, 100)
	dev.fresh <- fresh
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	readReport(122, fresh)
}

func waitForDeadlineCount(t *testing.T, deadlines <-chan struct{}, want int) {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for i := 0; i < want; i++ {
		select {
		case <-deadlines:
		case <-timer.C:
			t.Fatalf("timed out waiting for %d IN attempt deadline expirations", want)
		}
	}
}

func assertAsyncINUnlinkResponses(t *testing.T, conn net.Conn, unlinkSeqs ...uint32) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	defer conn.SetReadDeadline(time.Time{})
	want := make(map[uint32]bool, len(unlinkSeqs))
	for _, seq := range unlinkSeqs {
		want[seq] = true
	}
	for range unlinkSeqs {
		var response [48]byte
		if _, err := io.ReadFull(conn, response[:]); err != nil {
			t.Fatalf("read RET_UNLINK: %v", err)
		}
		if got := binary.BigEndian.Uint32(response[0:4]); got != usbip.RetUnlinkCode {
			t.Fatalf("response command = %#x, want RET_UNLINK", got)
		}
		seq := binary.BigEndian.Uint32(response[4:8])
		if !want[seq] {
			t.Fatalf("unexpected or duplicate RET_UNLINK sequence %d", seq)
		}
		delete(want, seq)
		if got := int32(binary.BigEndian.Uint32(response[20:24])); got != -104 {
			t.Fatalf("RET_UNLINK sequence %d status = %d, want -ECONNRESET (-104)", seq, got)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing RET_UNLINK responses for sequences %v", want)
	}
}

type overlappingBufferedINDevice struct {
	entered    chan []byte
	release    chan struct{}
	mu         sync.Mutex
	next       byte
	descriptor rootusb.Descriptor
}

func newOverlappingBufferedINDevice() *overlappingBufferedINDevice {
	return &overlappingBufferedINDevice{
		entered: make(chan []byte, 2),
		release: make(chan struct{}),
		descriptor: rootusb.Descriptor{
			Device: rootusb.DeviceDescriptor{BNumConfigurations: 1, Speed: 3},
			Interfaces: []rootusb.InterfaceConfig{{
				Descriptor: rootusb.InterfaceDescriptor{BInterfaceNumber: 0, BNumEndpoints: 1},
				Endpoints:  []rootusb.EndpointDescriptor{{BEndpointAddress: 0x81, BMAttributes: 0x03, BInterval: 0xff}},
			}},
		},
	}
}

func (d *overlappingBufferedINDevice) HandleTransfer(context.Context, uint32, uint32, []byte) []byte {
	return nil
}

func (d *overlappingBufferedINDevice) HandleInterruptIN(ctx context.Context, ep uint32, dst []byte) []byte {
	if ep != 1 {
		return nil
	}
	d.entered <- dst
	select {
	case <-ctx.Done():
		return nil
	case <-d.release:
		d.mu.Lock()
		d.next++
		marker := d.next
		d.mu.Unlock()
		dst[0] = marker
		return dst[:1]
	}
}

func (d *overlappingBufferedINDevice) GetDescriptor() *rootusb.Descriptor { return &d.descriptor }

func (d *overlappingBufferedINDevice) GetDeviceSpecificArgs() map[string]any { return nil }

func TestOverlappingBufferedINRequestsUseIndependentWorkerAndFallbackScratch(t *testing.T) {
	dev := newOverlappingBufferedINDevice()
	_, conn := startAsyncINTestSession(t, dev, 3063)
	first := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: 131, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 64}
	if err := first.Write(conn); err != nil {
		t.Fatalf("submit buffered IN sequence 131: %v", err)
	}
	var firstScratch []byte
	select {
	case firstScratch = <-dev.entered:
	case <-time.After(time.Second):
		t.Fatal("first buffered IN request did not enter the device")
	}

	second := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: 132, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 64}
	if err := second.Write(conn); err != nil {
		t.Fatalf("submit buffered IN sequence 132: %v", err)
	}
	assertNoAsyncINResponse(t, conn)
	// The reader processed both requests before the held first report is released.
	noopUnlink := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: 133, Dir: usbip.DirIn, Ep: 1}, UnlinkSeqnum: 999}
	if err := noopUnlink.Write(conn); err != nil {
		t.Fatalf("write no-op UNLINK: %v", err)
	}
	var unlinkResponse [48]byte
	if _, err := io.ReadFull(conn, unlinkResponse[:]); err != nil {
		t.Fatalf("read no-op RET_UNLINK: %v", err)
	}
	if got := binary.BigEndian.Uint32(unlinkResponse[:4]); got != usbip.RetUnlinkCode || binary.BigEndian.Uint32(unlinkResponse[4:8]) != 133 {
		t.Fatalf("no-op unlink response command/sequence = %#x/%d, want RET_UNLINK/133", got, binary.BigEndian.Uint32(unlinkResponse[4:8]))
	}
	select {
	case <-dev.entered:
		t.Fatal("second ordered buffered request entered before the first was released")
	default:
	}
	close(dev.release)
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	firstReport := readAsyncINResponse(t, conn, 131)
	secondScratch := <-dev.entered
	secondReport := readAsyncINResponse(t, conn, 132)
	if len(firstScratch) < 64 || len(secondScratch) < 64 || &firstScratch[0] == &secondScratch[0] {
		t.Fatal("overlapping worker and fallback calls did not receive independent 64-byte scratch buffers")
	}
	if len(firstReport) != 1 || firstReport[0] != 1 || len(secondReport) != 1 || secondReport[0] != 2 {
		t.Fatalf("ordered buffered reports = %v then %v, want marker 1 then 2", firstReport, secondReport)
	}
}

type immediateNilThenReportBufferedINDevice struct {
	entered    chan int
	mu         sync.Mutex
	calls      int
	descriptor rootusb.Descriptor
}

func newImmediateNilThenReportBufferedINDevice() *immediateNilThenReportBufferedINDevice {
	return &immediateNilThenReportBufferedINDevice{
		entered: make(chan int, 4),
		descriptor: rootusb.Descriptor{
			Device: rootusb.DeviceDescriptor{BNumConfigurations: 1, Speed: 3},
			Interfaces: []rootusb.InterfaceConfig{{
				Descriptor: rootusb.InterfaceDescriptor{BInterfaceNumber: 0, BNumEndpoints: 1},
				Endpoints:  []rootusb.EndpointDescriptor{{BEndpointAddress: 0x81, BMAttributes: 0x03, BInterval: 1}},
			}},
		},
	}
}

func (d *immediateNilThenReportBufferedINDevice) HandleTransfer(context.Context, uint32, uint32, []byte) []byte {
	return nil
}

func (d *immediateNilThenReportBufferedINDevice) InterruptINWaitBudget(ep uint32) time.Duration {
	if ep == 1 {
		return time.Second
	}
	return 0
}

func (d *immediateNilThenReportBufferedINDevice) HandleInterruptIN(_ context.Context, ep uint32, dst []byte) []byte {
	d.mu.Lock()
	d.calls++
	call := d.calls
	d.mu.Unlock()
	d.entered <- call
	if ep != 1 || call == 1 {
		return nil
	}
	dst[0] = 0x5a
	return dst[:1]
}

func (d *immediateNilThenReportBufferedINDevice) GetDescriptor() *rootusb.Descriptor {
	return &d.descriptor
}

func (d *immediateNilThenReportBufferedINDevice) GetDeviceSpecificArgs() map[string]any { return nil }

func TestBufferedImmediateNilParksWithoutHoldingEndpointGate(t *testing.T) {
	dev := newImmediateNilThenReportBufferedINDevice()
	_, conn := startAsyncINTestSession(t, dev, 3066)
	submit := func(seq uint32) {
		t.Helper()
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 1}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("submit buffered IN sequence %d: %v", seq, err)
		}
	}

	submit(201)
	select {
	case call := <-dev.entered:
		if call != 1 {
			t.Fatalf("first buffered IN call number = %d, want 1", call)
		}
	case <-time.After(time.Second):
		t.Fatal("first buffered IN call did not enter")
	}
	select {
	case call := <-dev.entered:
		t.Fatalf("immediate-nil request spun into call %d while parked", call)
	case <-time.After(50 * time.Millisecond):
	}
	assertNoAsyncINResponse(t, conn)

	submit(202)
	select {
	case call := <-dev.entered:
		if call != 2 {
			t.Fatalf("second buffered IN call number = %d, want 2", call)
		}
	case <-time.After(time.Second):
		t.Fatal("second request could not enter while the first was parked after immediate nil")
	}
	if report := readAsyncINResponse(t, conn, 202); len(report) != 1 || report[0] != 0x5a {
		t.Fatalf("second buffered IN report = % x, want 5a", report)
	}
	unlink := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: 203, Dir: usbip.DirIn, Ep: 1}, UnlinkSeqnum: 201}
	if err := unlink.Write(conn); err != nil {
		t.Fatalf("unlink parked buffered request: %v", err)
	}
	assertAsyncINUnlinkResponses(t, conn, 203)
	assertNoAsyncINResponse(t, conn)
}

type independentBufferedEndpointsDevice struct {
	firstEntered  chan struct{}
	firstRelease  chan struct{}
	secondEntered chan struct{}
	descriptor    rootusb.Descriptor
}

func newIndependentBufferedEndpointsDevice() *independentBufferedEndpointsDevice {
	return &independentBufferedEndpointsDevice{
		firstEntered: make(chan struct{}, 1), firstRelease: make(chan struct{}), secondEntered: make(chan struct{}, 1),
		descriptor: rootusb.Descriptor{
			Device: rootusb.DeviceDescriptor{BNumConfigurations: 1, Speed: 3},
			Interfaces: []rootusb.InterfaceConfig{{
				Descriptor: rootusb.InterfaceDescriptor{BInterfaceNumber: 0, BNumEndpoints: 2},
				Endpoints: []rootusb.EndpointDescriptor{
					{BEndpointAddress: 0x81, BMAttributes: 0x03, BInterval: 1},
					{BEndpointAddress: 0x82, BMAttributes: 0x03, BInterval: 1},
				},
			}},
		},
	}
}

func (d *independentBufferedEndpointsDevice) HandleTransfer(context.Context, uint32, uint32, []byte) []byte {
	return nil
}

func (d *independentBufferedEndpointsDevice) InterruptINWaitBudget(ep uint32) time.Duration {
	if ep == 1 || ep == 2 {
		return time.Second
	}
	return 0
}

func (d *independentBufferedEndpointsDevice) HandleInterruptIN(ctx context.Context, ep uint32, dst []byte) []byte {
	switch ep {
	case 1:
		d.firstEntered <- struct{}{}
		select {
		case <-d.firstRelease:
			dst[0] = 1
			return dst[:1]
		case <-ctx.Done():
			return nil
		}
	case 2:
		d.secondEntered <- struct{}{}
		dst[0] = 2
		return dst[:1]
	default:
		return nil
	}
}

func (d *independentBufferedEndpointsDevice) GetDescriptor() *rootusb.Descriptor {
	return &d.descriptor
}

func (d *independentBufferedEndpointsDevice) GetDeviceSpecificArgs() map[string]any { return nil }

func TestBufferedINEndpointGatesRemainIndependent(t *testing.T) {
	dev := newIndependentBufferedEndpointsDevice()
	_, conn := startAsyncINTestSession(t, dev, 3067)
	submit := func(seq, ep uint32) {
		t.Helper()
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: ep}, TransferBufferLen: 1}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("submit endpoint %d IN sequence %d: %v", ep, seq, err)
		}
	}

	submit(211, 1)
	select {
	case <-dev.firstEntered:
	case <-time.After(time.Second):
		t.Fatal("first endpoint did not enter its handler")
	}
	submit(212, 2)
	select {
	case <-dev.secondEntered:
	case <-time.After(time.Second):
		t.Fatal("second endpoint was serialized behind the first endpoint gate")
	}
	if report := readAsyncINResponse(t, conn, 212); len(report) != 1 || report[0] != 2 {
		t.Fatalf("second endpoint report = % x, want 02", report)
	}
	close(dev.firstRelease)
	if report := readAsyncINResponse(t, conn, 211); len(report) != 1 || report[0] != 1 {
		t.Fatalf("first endpoint report = % x, want 01", report)
	}
}

func TestAsyncINWorkersExitOnClientEOFWhileDeviceRemainsAttached(t *testing.T) {
	dev := newOverlappingINDevice()
	server, conn := startAsyncINTestSession(t, dev, 3060)
	for _, seq := range []uint32{111, 112} {
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 8}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("submit IN sequence %d: %v", seq, err)
		}
	}
	for range 2 {
		select {
		case <-dev.entered:
		case <-time.After(time.Second):
			t.Fatal("overlapping IN requests did not both enter HandleTransfer")
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close imported client connection: %v", err)
	}
	for range 2 {
		select {
		case <-dev.cancelled:
		case <-time.After(time.Second):
			t.Fatal("client EOF did not cancel all in-flight IN requests")
		}
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- server.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("close server after client EOF: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("server close did not join workers after client EOF while the device remained attached")
	}
}

func TestAsyncINDataResponsePreservesSequenceLengthAndBytes(t *testing.T) {
	want := []byte{0x11, 0x22, 0x33}
	dev := newImmediateINDevice(want)
	_, conn := startAsyncINTestSession(t, dev, 3052)
	cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: 7, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 8}
	if err := cmd.Write(conn); err != nil {
		t.Fatal(err)
	}
	waitForINTransfer(t, dev)

	var response [48]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil {
		t.Fatalf("read RET_SUBMIT: %v", err)
	}
	if got := binary.BigEndian.Uint32(response[0:4]); got != usbip.RetSubmitCode {
		t.Fatalf("response command = %#x, want RET_SUBMIT", got)
	}
	if got := binary.BigEndian.Uint32(response[4:8]); got != 7 {
		t.Fatalf("RET_SUBMIT sequence = %d, want 7", got)
	}
	if got := binary.BigEndian.Uint32(response[24:28]); got != uint32(len(want)) {
		t.Fatalf("RET_SUBMIT actual length = %d, want %d", got, len(want))
	}
	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read RET_SUBMIT payload: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("RET_SUBMIT payload = % x, want % x", got, want)
	}
}

func TestBufferedConsecutiveAsyncINSubmitsCompleteIndependently(t *testing.T) {
	want := []byte{0x11, 0x22, 0x33}
	dev := newImmediateINDevice(want)
	_, conn := startAsyncINTestSession(t, dev, 3054)

	var requests bytes.Buffer
	for _, seq := range []uint32{41, 42} {
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 8}
		if err := cmd.Write(&requests); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.Write(requests.Bytes()); err != nil {
		t.Fatal(err)
	}

	seen := make(map[uint32]bool, 2)
	for range 2 {
		var response [48]byte
		if _, err := io.ReadFull(conn, response[:]); err != nil {
			t.Fatalf("read RET_SUBMIT: %v", err)
		}
		if got := binary.BigEndian.Uint32(response[0:4]); got != usbip.RetSubmitCode {
			t.Fatalf("response command = %#x, want RET_SUBMIT", got)
		}
		seq := binary.BigEndian.Uint32(response[4:8])
		if seq != 41 && seq != 42 {
			t.Fatalf("RET_SUBMIT sequence = %d, want 41 or 42", seq)
		}
		if seen[seq] {
			t.Fatalf("duplicate RET_SUBMIT sequence %d", seq)
		}
		seen[seq] = true
		if got := binary.BigEndian.Uint32(response[24:28]); got != uint32(len(want)) {
			t.Fatalf("RET_SUBMIT actual length = %d, want %d", got, len(want))
		}
		payload := make([]byte, len(want))
		if _, err := io.ReadFull(conn, payload); err != nil {
			t.Fatalf("read RET_SUBMIT payload: %v", err)
		}
		if !bytes.Equal(payload, want) {
			t.Fatalf("RET_SUBMIT payload = % x, want % x", payload, want)
		}
	}
}

func TestXbox360AndDualSenseEdgeUSBIPINRegression(t *testing.T) {
	xbox, err := xbox360.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	edge, err := dualsense.NewEdge(nil)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		dev          rootusb.Device
		bus          uint32
		endpoint     uint32
		addr         byte
		interval     byte
		reportLen    int
		reportID     byte
		update       func()
		check        func(*testing.T, []byte)
		checkNeutral func(*testing.T, []byte)
	}{
		{
			name: "xbox360", dev: xbox, bus: 3056, endpoint: 1,
			addr: 0x81, interval: 4, reportLen: 20, reportID: 0x00,
			update: func() {
				xbox.UpdateInputState(xbox360.InputState{Buttons: xbox360.ButtonA})
			},
			check: func(t *testing.T, report []byte) {
				if report[3]&0x10 == 0 {
					t.Fatal("Xbox360 A button missing from report")
				}
			},
			checkNeutral: func(t *testing.T, report []byte) {
				if report[2] != 0 || report[3] != 0 {
					t.Fatalf("initial Xbox360 buttons = %02x %02x, want neutral", report[2], report[3])
				}
			},
		},
		{
			name: "dualsenseedge", dev: edge, bus: 3057, endpoint: 4,
			addr: 0x84, interval: 2, reportLen: 64, reportID: 0x01,
			update: func() {
				edge.UpdateInputState(&dualsense.InputState{GyroX: 0x1234})
			},
			check: func(t *testing.T, report []byte) {
				if got := binary.LittleEndian.Uint16(report[16:18]); got != 0x1234 {
					t.Fatalf("DualSense Edge gyro X = %#x, want 0x1234", got)
				}
			},
			checkNeutral: func(t *testing.T, report []byte) {
				if !bytes.Equal(report[1:5], []byte{0x80, 0x80, 0x80, 0x80}) {
					t.Fatalf("initial DualSense Edge stick axes = % x, want centered", report[1:5])
				}
				if got := binary.LittleEndian.Uint16(report[16:18]); got != 0 {
					t.Fatalf("initial DualSense Edge gyro X = %#x, want neutral", got)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := tc.dev.(interface {
				InterruptINWaitBudget(uint32) time.Duration
			}); ok {
				t.Fatal("non-Deck device unexpectedly overrides the interrupt IN wait budget")
			}

			foundEndpoint := false
			for _, iface := range tc.dev.GetDescriptor().Interfaces {
				for _, endpoint := range iface.Endpoints {
					if endpoint.BEndpointAddress == tc.addr {
						foundEndpoint = true
						if endpoint.BInterval != tc.interval {
							t.Fatalf("endpoint %#x interval = %d, want %d", tc.addr, endpoint.BInterval, tc.interval)
						}
					}
				}
			}
			if !foundEndpoint {
				t.Fatalf("IN endpoint %#x not found", tc.addr)
			}

			_, conn := startAsyncINTestSession(t, tc.dev, tc.bus)
			if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			defer conn.SetReadDeadline(time.Time{})

			submit := func(seq uint32) {
				t.Helper()
				cmd := usbip.CmdSubmit{
					Basic: usbip.HeaderBasic{
						Command: usbip.CmdSubmitCode,
						Seqnum:  seq,
						Dir:     usbip.DirIn,
						Ep:      tc.endpoint,
					},
					TransferBufferLen: 64,
				}
				if err := cmd.Write(conn); err != nil {
					t.Fatal(err)
				}
			}
			read := func(seq uint32) []byte {
				t.Helper()
				submit(seq)
				report := readAsyncINResponse(t, conn, seq)
				if len(report) != tc.reportLen {
					t.Fatalf("%s report length = %d, want %d", tc.name, len(report), tc.reportLen)
				}
				if report[0] != tc.reportID {
					t.Fatalf("%s report ID = %#x, want %#x", tc.name, report[0], tc.reportID)
				}
				return report
			}

			tc.checkNeutral(t, read(1))
			tc.update()
			updated := read(2)
			tc.check(t, updated) // Updated state reaches the host.
			if tc.name == "xbox360" {
				submit(3)
				assertNoAsyncINResponse(t, conn)
			} else {
				idle := read(3) // Devices with a timeout report preserve their own latest-state behavior.
				tc.check(t, idle)
				if tc.name == "dualsenseedge" {
					if idle[7] != updated[7]+1 {
						t.Fatalf("DualSense Edge timeout sequence = %d, want next after %d", idle[7], updated[7])
					}
					updatedTimestamp := binary.LittleEndian.Uint32(updated[28:32])
					idleTimestamp := binary.LittleEndian.Uint32(idle[28:32])
					if idleTimestamp <= updatedTimestamp {
						t.Fatalf("DualSense Edge timeout timestamp = %d, want greater than %d", idleTimestamp, updatedTimestamp)
					}
				}
			}
		})
	}
}

type observedXbox360INDevice struct {
	*xbox360.Xbox360
	waitBudget time.Duration
	timeouts   chan struct{}
	entered    chan struct{}
}

func (d *observedXbox360INDevice) InterruptINWaitBudget(ep uint32) time.Duration {
	if ep == 1 {
		return d.waitBudget
	}
	return 0
}

func (d *observedXbox360INDevice) HandleInterruptIN(ctx context.Context, ep uint32, dst []byte) []byte {
	select {
	case d.entered <- struct{}{}:
	default:
	}

	report := d.Xbox360.HandleInterruptIN(ctx, ep, dst)
	if report == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		select {
		case d.timeouts <- struct{}{}:
		default:
		}
	}
	return report
}

type gatedXbox360INDevice struct {
	*xbox360.Xbox360
	entered chan struct{}
	claimed chan []byte
	mu      sync.Mutex
	release chan struct{}
}

func (d *gatedXbox360INDevice) holdNextReport(release chan struct{}) {
	d.mu.Lock()
	d.release = release
	d.mu.Unlock()
}

func (d *gatedXbox360INDevice) InterruptINWaitBudget(ep uint32) time.Duration {
	if ep == 1 {
		return time.Second
	}
	return 0
}

func (d *gatedXbox360INDevice) HandleInterruptIN(ctx context.Context, ep uint32, dst []byte) []byte {
	if ep == 1 {
		d.entered <- struct{}{}
	}
	report := d.Xbox360.HandleInterruptIN(ctx, ep, dst)
	if ep == 1 && report != nil {
		d.mu.Lock()
		release := d.release
		d.release = nil
		d.mu.Unlock()
		if release != nil {
			d.claimed <- append([]byte(nil), report...)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	return report
}

func TestXbox360OverlappingINReportsPreserveFreshInputOrder(t *testing.T) {
	xbox, err := xbox360.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	dev := &gatedXbox360INDevice{
		Xbox360: xbox, entered: make(chan struct{}, 3), claimed: make(chan []byte, 1),
	}
	_, conn := startAsyncINTestSession(t, dev, 3065)
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	defer conn.SetReadDeadline(time.Time{})

	submit := func(seq uint32) {
		t.Helper()
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 20}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("submit Xbox360 IN sequence %d: %v", seq, err)
		}
	}

	submit(60)
	neutral := readAsyncINResponse(t, conn, 60)
	if len(neutral) != 20 || neutral[3]&0x10 != 0 {
		t.Fatalf("initial Xbox360 report = % x, want neutral", neutral)
	}
	select {
	case <-dev.entered:
	default:
		t.Fatal("initial Xbox360 request did not enter the device")
	}
	firstRelease := make(chan struct{})
	dev.holdNextReport(firstRelease)
	submit(61)
	select {
	case <-dev.entered:
	case <-time.After(time.Second):
		t.Fatal("first Xbox360 request did not enter the device")
	}
	xbox.UpdateInputState(xbox360.InputState{Buttons: xbox360.ButtonA})
	var firstGenerated []byte
	select {
	case firstGenerated = <-dev.claimed:
	case <-time.After(time.Second):
		t.Fatal("first fresh Xbox360 report was not generated")
	}
	if firstGenerated[3]&0x10 == 0 {
		t.Fatalf("first generated Xbox360 report = % x, want A pressed", firstGenerated)
	}

	submit(62)
	assertNoAsyncINResponse(t, conn)
	noopUnlink := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: 63, Dir: usbip.DirIn, Ep: 1}, UnlinkSeqnum: 999}
	if err := noopUnlink.Write(conn); err != nil {
		t.Fatalf("write no-op UNLINK: %v", err)
	}
	var unlinkResponse [48]byte
	if _, err := io.ReadFull(conn, unlinkResponse[:]); err != nil {
		t.Fatalf("read no-op RET_UNLINK: %v", err)
	}
	if got := binary.BigEndian.Uint32(unlinkResponse[:4]); got != usbip.RetUnlinkCode || binary.BigEndian.Uint32(unlinkResponse[4:8]) != 63 {
		t.Fatalf("no-op unlink response command/sequence = %#x/%d, want RET_UNLINK/63", got, binary.BigEndian.Uint32(unlinkResponse[4:8]))
	}
	select {
	case <-dev.entered:
		t.Fatal("second ordered Xbox360 handler entered before the first report was written")
	default:
	}

	xbox.UpdateInputState(xbox360.InputState{})
	close(firstRelease)
	pressed := readAsyncINResponse(t, conn, 61)
	released := readAsyncINResponse(t, conn, 62)
	if len(pressed) != 20 || pressed[3]&0x10 == 0 {
		t.Fatalf("first Xbox360 wire report = % x, want A pressed", pressed)
	}
	if len(released) != 20 || released[3]&0x10 != 0 {
		t.Fatalf("second Xbox360 wire report = % x, want A released", released)
	}
}

type gatedDualSenseEdgeINReport struct {
	data   []byte
	ctxErr error
}

type gatedDualSenseEdgeINDevice struct {
	*dualsense.DualSense
	entered chan struct{}
	claimed chan gatedDualSenseEdgeINReport
	mu      sync.Mutex
	release chan struct{}
}

func (d *gatedDualSenseEdgeINDevice) holdNextReport(release chan struct{}) {
	d.mu.Lock()
	d.release = release
	d.mu.Unlock()
}

func (d *gatedDualSenseEdgeINDevice) HandleInterruptIN(ctx context.Context, ep uint32, dst []byte) []byte {
	if ep == 4 {
		select {
		case d.entered <- struct{}{}:
		default:
		}
	}
	report := d.DualSense.HandleInterruptIN(ctx, ep, dst)
	if ep == 4 && report != nil {
		d.mu.Lock()
		release := d.release
		d.release = nil
		d.mu.Unlock()
		if release != nil {
			d.claimed <- gatedDualSenseEdgeINReport{data: append([]byte(nil), report...), ctxErr: ctx.Err()}
			<-release
		}
	}
	return report
}

func TestDualSenseEdgeINReportOrderAcrossDeadlineAndSequenceWrap(t *testing.T) {
	edge, err := dualsense.NewEdge(nil)
	if err != nil {
		t.Fatal(err)
	}
	dev := &gatedDualSenseEdgeINDevice{
		DualSense: edge, entered: make(chan struct{}, 4), claimed: make(chan gatedDualSenseEdgeINReport, 1),
	}
	_, conn := startAsyncINTestSession(t, dev, 3068)
	submit := func(seq uint32) {
		t.Helper()
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: 4}, TransferBufferLen: 64}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("submit DualSense Edge IN sequence %d: %v", seq, err)
		}
	}

	submit(70)
	initial := readAsyncINResponse(t, conn, 70)
	if len(initial) != 64 {
		t.Fatalf("initial DualSense Edge report length = %d, want 64", len(initial))
	}
	if initial[7] != 1 {
		t.Fatalf("initial DualSense Edge report sequence = %d, want 1", initial[7])
	}
	select {
	case <-dev.entered:
	default:
		t.Fatal("initial DualSense Edge request did not enter the device")
	}

	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	dev.holdNextReport(release)
	submit(71)
	select {
	case <-dev.entered:
	case <-time.After(time.Second):
		t.Fatal("deadline-generated DualSense Edge request did not enter the device")
	}
	var firstGenerated gatedDualSenseEdgeINReport
	select {
	case firstGenerated = <-dev.claimed:
	case <-time.After(time.Second):
		t.Fatal("deadline-generated DualSense Edge report was not claimed")
	}
	if !errors.Is(firstGenerated.ctxErr, context.DeadlineExceeded) || len(firstGenerated.data) != 64 {
		t.Fatalf("first overlapping DualSense Edge report ctx/length = %v/%d, want deadline/64", firstGenerated.ctxErr, len(firstGenerated.data))
	}
	if firstGenerated.data[7] != 2 {
		t.Fatalf("first overlapping DualSense Edge sequence = %d, want 2", firstGenerated.data[7])
	}

	submit(72)
	assertNoAsyncINResponse(t, conn)
	noopUnlink := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: 73, Dir: usbip.DirIn, Ep: 4}, UnlinkSeqnum: 999}
	if err := noopUnlink.Write(conn); err != nil {
		t.Fatalf("write no-op UNLINK: %v", err)
	}
	var unlinkResponse [48]byte
	if _, err := io.ReadFull(conn, unlinkResponse[:]); err != nil {
		t.Fatalf("read no-op RET_UNLINK: %v", err)
	}
	if got := binary.BigEndian.Uint32(unlinkResponse[:4]); got != usbip.RetUnlinkCode || binary.BigEndian.Uint32(unlinkResponse[4:8]) != 73 {
		t.Fatalf("no-op unlink response command/sequence = %#x/%d, want RET_UNLINK/73", got, binary.BigEndian.Uint32(unlinkResponse[4:8]))
	}
	edge.UpdateInputState(&dualsense.InputState{GyroX: 0x1234})
	releaseOnce.Do(func() { close(release) })

	first := readAsyncINResponse(t, conn, 71)
	second := readAsyncINResponse(t, conn, 72)
	if len(first) != 64 {
		t.Fatalf("first wire DualSense Edge report length = %d, want 64", len(first))
	}
	if first[7] != 2 {
		t.Fatalf("first wire DualSense Edge sequence = %d, want 2", first[7])
	}
	if len(second) != 64 {
		t.Fatalf("second wire DualSense Edge report length = %d, want 64", len(second))
	}
	if second[7] != 3 || binary.LittleEndian.Uint16(second[16:18]) != 0x1234 {
		t.Fatalf("second wire DualSense Edge sequence/gyro = %d/%#x, want 3/0x1234", second[7], binary.LittleEndian.Uint16(second[16:18]))
	}

	wantSequence := second[7]
	for i := range 254 {
		seq := uint32(1000 + i)
		submit(seq)
		report := readAsyncINResponse(t, conn, seq)
		wantSequence++
		if len(report) != 64 {
			t.Fatalf("deadline report %d length = %d, want 64", i, len(report))
		}
		if report[7] != wantSequence {
			t.Fatalf("deadline report %d sequence = %d, want %d", i, report[7], wantSequence)
		}
	}
}

func TestXbox360NAKIdleWireBehavior(t *testing.T) {
	xbox, err := xbox360.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	dev := &observedXbox360INDevice{
		Xbox360:    xbox,
		waitBudget: 4 * time.Millisecond,
		timeouts:   make(chan struct{}, 128),
		entered:    make(chan struct{}, 128),
	}
	_, conn := startAsyncINTestSession(t, dev, 3063)
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	defer conn.SetReadDeadline(time.Time{})

	submit := func(seq uint32) {
		t.Helper()
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 20}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("submit Xbox360 IN sequence %d: %v", seq, err)
		}
	}
	readReport := func(seq uint32) []byte {
		t.Helper()
		return readAsyncINResponse(t, conn, seq)
	}
	assertNeutral := func(report []byte) {
		t.Helper()
		if len(report) != 20 {
			t.Fatalf("Xbox360 report length = %d, want 20", len(report))
		}
		if report[2] != 0 || report[3] != 0 {
			t.Fatalf("Xbox360 button bytes = %02x %02x, want neutral", report[2], report[3])
		}
	}
	discardTimeouts := func() {
		t.Helper()
		for {
			select {
			case <-dev.timeouts:
			default:
				return
			}
		}
	}

	submit(41)
	assertNeutral(readReport(41))

	discardTimeouts()
	submit(42)
	waitForDeadlineCount(t, dev.timeouts, 3)
	assertNoAsyncINResponse(t, conn)
	xbox.UpdateInputState(xbox360.InputState{}) // An identical state submission remains fresh input.
	assertNeutral(readReport(42))

	discardTimeouts()
	submit(43)
	waitForDeadlineCount(t, dev.timeouts, 3)
	assertNoAsyncINResponse(t, conn)
	xbox.UpdateInputState(xbox360.InputState{Buttons: xbox360.ButtonA})
	pressed := readReport(43)
	if len(pressed) != 20 || pressed[3]&0x10 == 0 {
		t.Fatalf("Xbox360 A-button report = % x, want A pressed", pressed)
	}

	discardTimeouts()
	submit(44)
	xbox.UpdateInputState(xbox360.InputState{})
	released := readReport(44)
	if len(released) != 20 || released[3]&0x10 != 0 {
		t.Fatalf("Xbox360 A-button release report = % x, want A released", released)
	}

	discardTimeouts()
	submit(45)
	waitForDeadlineCount(t, dev.timeouts, 3)
	assertNoAsyncINResponse(t, conn)
	unlink := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: 46, Dir: usbip.DirIn, Ep: 1}, UnlinkSeqnum: 45}
	if err := unlink.Write(conn); err != nil {
		t.Fatalf("unlink idle Xbox360 IN: %v", err)
	}
	assertAsyncINUnlinkResponses(t, conn, 46)
	assertNoAsyncINResponse(t, conn)
}

func TestXbox360PendingFallbackINCanBeUnlinkedIndependently(t *testing.T) {
	xbox, err := xbox360.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	dev := &observedXbox360INDevice{
		Xbox360:    xbox,
		waitBudget: time.Second,
		timeouts:   make(chan struct{}, 16),
		entered:    make(chan struct{}, 16),
	}
	_, conn := startAsyncINTestSession(t, dev, 3064)
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	defer conn.SetReadDeadline(time.Time{})

	submit := func(seq uint32) {
		t.Helper()
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 20}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("submit Xbox360 IN sequence %d: %v", seq, err)
		}
	}
	unlink := func(unlinkSeq, requestSeq uint32) {
		t.Helper()
		cmd := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: unlinkSeq, Dir: usbip.DirIn, Ep: 1}, UnlinkSeqnum: requestSeq}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("unlink Xbox360 IN sequence %d: %v", requestSeq, err)
		}
		assertAsyncINUnlinkResponses(t, conn, unlinkSeq)
		assertNoAsyncINResponse(t, conn)
	}

	submit(51)
	readAsyncINResponse(t, conn, 51)
	<-dev.entered
	submit(52)
	select {
	case <-dev.entered:
	case <-time.After(time.Second):
		t.Fatal("persistent-worker Xbox360 request did not enter the device")
	}
	submit(53)
	unlink(54, 53)
	xbox.UpdateInputState(xbox360.InputState{Buttons: xbox360.ButtonA})
	if report := readAsyncINResponse(t, conn, 52); len(report) != 20 || report[3]&0x10 == 0 {
		t.Fatalf("live Xbox360 request after fallback UNLINK = % x, want A pressed", report)
	}
	select {
	case <-dev.entered:
		t.Fatal("unlinked fallback entered HandleInterruptIN after the gate opened")
	case <-time.After(50 * time.Millisecond):
	}
}

type observedSteamDeckINDevice struct {
	*steamdeck.SteamDeck
	entered chan struct{}
}

func (d *observedSteamDeckINDevice) DeviceOwnsInterruptINWait(ep uint32) bool {
	return d.SteamDeck.DeviceOwnsInterruptINWait(ep)
}

type observedSteamDeckAuxINDevice struct {
	*steamdeck.SteamDeck
	descriptor rootusb.Descriptor
	entered    chan uint32
	returned   chan uint32
	deadlines  chan time.Time
	waitBudget time.Duration
}

func newObservedSteamDeckAuxINDevice(t *testing.T, descriptorInterval uint8, waitBudget time.Duration) *observedSteamDeckAuxINDevice {
	t.Helper()
	deck, err := steamdeck.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := *deck.GetDescriptor()
	descriptor.Interfaces = append([]rootusb.InterfaceConfig(nil), descriptor.Interfaces...)
	found := map[uint8]bool{}
	for i := range descriptor.Interfaces {
		descriptor.Interfaces[i].Endpoints = append([]rootusb.EndpointDescriptor(nil), descriptor.Interfaces[i].Endpoints...)
		for j := range descriptor.Interfaces[i].Endpoints {
			address := descriptor.Interfaces[i].Endpoints[j].BEndpointAddress
			if address == 0x81 || address == 0x82 {
				descriptor.Interfaces[i].Endpoints[j].BInterval = descriptorInterval
				found[address] = true
			}
		}
	}
	if !found[0x81] || !found[0x82] {
		t.Fatalf("Steam Deck auxiliary endpoints missing from descriptor: %#v", found)
	}
	return &observedSteamDeckAuxINDevice{
		SteamDeck:  deck,
		descriptor: descriptor,
		entered:    make(chan uint32, 4),
		returned:   make(chan uint32, 4),
		deadlines:  make(chan time.Time, 4),
		waitBudget: waitBudget,
	}
}

func (d *observedSteamDeckAuxINDevice) GetDescriptor() *rootusb.Descriptor {
	return &d.descriptor
}

func (d *observedSteamDeckAuxINDevice) InterruptINWaitBudget(ep uint32) time.Duration {
	if (ep == 1 || ep == 2) && d.waitBudget > 0 {
		return d.waitBudget
	}
	return 0
}

func (d *observedSteamDeckAuxINDevice) HandleInterruptIN(ctx context.Context, ep uint32, dst []byte) []byte {
	if ep == 1 || ep == 2 {
		if deadline, ok := ctx.Deadline(); ok {
			select {
			case d.deadlines <- deadline:
			default:
			}
		}
		select {
		case d.entered <- ep:
		default:
		}
	}
	report := d.SteamDeck.HandleInterruptIN(ctx, ep, dst)
	if ep == 1 || ep == 2 {
		select {
		case d.returned <- ep:
		default:
		}
	}
	return report
}

func waitForSteamDeckAuxIN(t *testing.T, events <-chan uint32, ep uint32, event string) {
	t.Helper()
	select {
	case got := <-events:
		if got != ep {
			t.Fatalf("Steam Deck auxiliary %s endpoint = %d, want %d", event, got, ep)
		}
	case <-time.After(time.Second):
		t.Fatalf("Steam Deck auxiliary endpoint %d did not %s", ep, event)
	}
}

func waitForSteamDeckAuxINDeadline(t *testing.T, deadlines <-chan time.Time, ep uint32) time.Time {
	t.Helper()
	select {
	case deadline := <-deadlines:
		return deadline
	case <-time.After(time.Second):
		t.Fatalf("Steam Deck auxiliary endpoint %d did not receive a deadline context", ep)
		return time.Time{}
	}
}

func (d *observedSteamDeckINDevice) HandleTransfer(ctx context.Context, ep uint32, dir uint32, out []byte) []byte {
	if dir == usbip.DirIn && ep == 3 {
		select {
		case d.entered <- struct{}{}:
		default:
		}
	}
	return d.SteamDeck.HandleTransfer(ctx, ep, dir, out)
}

func (d *observedSteamDeckINDevice) HandleInterruptIN(ctx context.Context, ep uint32, dst []byte) []byte {
	if ep == 3 {
		select {
		case d.entered <- struct{}{}:
		default:
		}
	}
	return d.SteamDeck.HandleInterruptIN(ctx, ep, dst)
}

type gatedSteamDeckINDevice struct {
	*steamdeck.SteamDeck
	entered      chan context.Context
	scratch      chan []byte
	beforeReturn chan struct{}
	claimed      chan struct{}
	afterClaim   chan struct{}
}

func (d *gatedSteamDeckINDevice) DeviceOwnsInterruptINWait(ep uint32) bool {
	return d.SteamDeck.DeviceOwnsInterruptINWait(ep)
}

func (d *gatedSteamDeckINDevice) HandleInterruptIN(ctx context.Context, ep uint32, dst []byte) []byte {
	if ep == 3 && d.entered != nil {
		d.entered <- ctx
	}
	if ep == 3 && d.scratch != nil {
		d.scratch <- dst
	}
	if ep == 3 && d.beforeReturn != nil {
		select {
		case <-d.beforeReturn:
		case <-ctx.Done():
			return nil
		}
	}
	report := d.SteamDeck.HandleInterruptIN(ctx, ep, dst)
	if ep == 3 && report != nil && d.claimed != nil {
		d.claimed <- struct{}{}
		select {
		case <-d.afterClaim:
		case <-ctx.Done():
		}
	}
	return report
}

func TestSteamDeckControllerUSBIPCompletionAndUnlinkOwnership(t *testing.T) {
	newDeck := func(t *testing.T) *steamdeck.SteamDeck {
		t.Helper()
		deck, err := steamdeck.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		return deck
	}

	writeSubmit := func(t *testing.T, conn net.Conn, seq uint32) {
		t.Helper()
		cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: seq, Dir: usbip.DirIn, Ep: 3}, TransferBufferLen: steamdeck.InputReportLen}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("submit Steam Deck IN sequence %d: %v", seq, err)
		}
	}
	writeUnlink := func(t *testing.T, conn net.Conn, unlinkSeq, requestSeq uint32) int32 {
		t.Helper()
		cmd := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: unlinkSeq, Dir: usbip.DirIn, Ep: 3}, UnlinkSeqnum: requestSeq}
		if err := cmd.Write(conn); err != nil {
			t.Fatalf("unlink Steam Deck IN sequence %d: %v", requestSeq, err)
		}
		if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		defer conn.SetReadDeadline(time.Time{})
		var response [48]byte
		if _, err := io.ReadFull(conn, response[:]); err != nil {
			t.Fatalf("read RET_UNLINK for request %d: %v", requestSeq, err)
		}
		if got := binary.BigEndian.Uint32(response[0:4]); got != usbip.RetUnlinkCode {
			t.Fatalf("unlink response command = %#x, want RET_UNLINK", got)
		}
		if got := binary.BigEndian.Uint32(response[4:8]); got != unlinkSeq {
			t.Fatalf("RET_UNLINK sequence = %d, want %d", got, unlinkSeq)
		}
		return int32(binary.BigEndian.Uint32(response[20:24]))
	}
	waitContext := func(t *testing.T, contexts <-chan context.Context) context.Context {
		t.Helper()
		select {
		case ctx := <-contexts:
			return ctx
		case <-time.After(time.Second):
			t.Fatal("Steam Deck controller request did not enter its device handler")
			return nil
		}
	}
	assertNoPerAttemptDeadline := func(t *testing.T, ctx context.Context) {
		t.Helper()
		if deadline, ok := ctx.Deadline(); ok {
			t.Fatalf("Steam Deck EP3 received per-attempt deadline %s; device clock must own the wait", deadline)
		}
	}
	assertFrame := func(t *testing.T, deck *steamdeck.SteamDeck, want uint32) {
		t.Helper()
		report, handled := deck.HandleControl(0xa1, 0x01, 0x0100, 0, steamdeck.InputReportLen, nil)
		if !handled || len(report) != steamdeck.InputReportLen {
			t.Fatalf("GET_REPORT handled/length = %v/%d", handled, len(report))
		}
		if got := binary.LittleEndian.Uint32(report[4:8]); got != want {
			t.Fatalf("GET_REPORT Frame = %d, want %d", got, want)
		}
	}

	t.Run("normal completion then unlink sees completed URB", func(t *testing.T) {
		deck := newDeck(t)
		dev := &gatedSteamDeckINDevice{SteamDeck: deck, entered: make(chan context.Context, 1)}
		_, conn := startAsyncINTestSession(t, dev, 3081)
		writeSubmit(t, conn, 101)
		ctx := waitContext(t, dev.entered)
		assertNoPerAttemptDeadline(t, ctx)
		report := readAsyncINResponse(t, conn, 101)
		if len(report) != steamdeck.InputReportLen || binary.LittleEndian.Uint32(report[4:8]) != 1 {
			t.Fatalf("RET_SUBMIT report length/frame = %d/%d, want %d/1", len(report), binary.LittleEndian.Uint32(report[4:8]), steamdeck.InputReportLen)
		}
		if got := writeUnlink(t, conn, 102, 101); got != 0 {
			t.Fatalf("UNLINK after completed RET_SUBMIT status = %d, want 0", got)
		}
		assertFrame(t, deck, 1)
	})

	t.Run("unlink before report claim consumes nothing", func(t *testing.T) {
		deck := newDeck(t)
		dev := &gatedSteamDeckINDevice{SteamDeck: deck, entered: make(chan context.Context, 1), beforeReturn: make(chan struct{})}
		_, conn := startAsyncINTestSession(t, dev, 3082)
		writeSubmit(t, conn, 111)
		ctx := waitContext(t, dev.entered)
		assertNoPerAttemptDeadline(t, ctx)
		if got := writeUnlink(t, conn, 112, 111); got != -104 {
			t.Fatalf("UNLINK before report claim status = %d, want -ECONNRESET (-104)", got)
		}
		close(dev.beforeReturn)
		assertNoLateAsyncINResponse(t, conn)
		assertFrame(t, deck, 0)
		writeSubmit(t, conn, 113)
		assertNoPerAttemptDeadline(t, waitContext(t, dev.entered))
		if got := binary.LittleEndian.Uint32(readAsyncINResponse(t, conn, 113)[4:8]); got != 1 {
			t.Fatalf("subsequent Steam Deck IN Frame = %d, want 1 after cancelled pre-claim request", got)
		}
	})

	t.Run("claimed report is not rolled back when unlink wins pending map", func(t *testing.T) {
		deck := newDeck(t)
		dev := &gatedSteamDeckINDevice{
			SteamDeck: deck, entered: make(chan context.Context, 1),
			claimed: make(chan struct{}, 1), afterClaim: make(chan struct{}),
		}
		_, conn := startAsyncINTestSession(t, dev, 3083)
		writeSubmit(t, conn, 121)
		ctx := waitContext(t, dev.entered)
		assertNoPerAttemptDeadline(t, ctx)
		select {
		case <-dev.claimed:
		case <-time.After(time.Second):
			t.Fatal("Steam Deck did not claim a report slot")
		}
		assertFrame(t, deck, 1)
		if got := writeUnlink(t, conn, 122, 121); got != -104 {
			t.Fatalf("UNLINK after device claim but before pending-map completion status = %d, want -ECONNRESET (-104)", got)
		}
		close(dev.afterClaim)
		assertNoLateAsyncINResponse(t, conn)
		assertFrame(t, deck, 1)
	})

	t.Run("overlapping IN requests preserve report-to-wire order", func(t *testing.T) {
		deck := newDeck(t)
		deck.UpdateInputState(&steamdeck.InputState{A: true, Pitch: 2345})
		dev := &gatedSteamDeckINDevice{
			SteamDeck: deck, entered: make(chan context.Context, 2), scratch: make(chan []byte, 2),
			claimed: make(chan struct{}, 2), afterClaim: make(chan struct{}),
		}
		_, conn := startAsyncINTestSession(t, dev, 3084)
		writeSubmit(t, conn, 131)
		assertNoPerAttemptDeadline(t, waitContext(t, dev.entered))
		select {
		case <-dev.claimed:
		case <-time.After(time.Second):
			t.Fatal("first Steam Deck report was not generated")
		}
		firstScratch := <-dev.scratch
		assertFrame(t, deck, 1)

		writeSubmit(t, conn, 132)
		assertNoAsyncINResponse(t, conn)
		if got := writeUnlink(t, conn, 133, 999); got != 0 {
			t.Fatalf("no-op UNLINK status = %d, want 0", got)
		}
		select {
		case <-dev.entered:
			t.Fatal("second ordered Steam Deck handler entered before the first report was written")
		default:
		}

		close(dev.afterClaim)
		first := readAsyncINResponse(t, conn, 131)
		second := readAsyncINResponse(t, conn, 132)
		secondScratch := <-dev.scratch
		if len(firstScratch) < steamdeck.InputReportLen || len(secondScratch) < steamdeck.InputReportLen || &firstScratch[0] == &secondScratch[0] {
			t.Fatal("overlapping Steam Deck IN requests did not receive independent 64-byte scratch buffers")
		}
		if len(first) != steamdeck.InputReportLen || binary.LittleEndian.Uint32(first[4:8]) != 1 {
			t.Fatalf("first wire report length/frame = %d/%d, want %d/1", len(first), binary.LittleEndian.Uint32(first[4:8]), steamdeck.InputReportLen)
		}
		if len(second) != steamdeck.InputReportLen || binary.LittleEndian.Uint32(second[4:8]) != 2 {
			t.Fatalf("second wire report length/frame = %d/%d, want %d/2", len(second), binary.LittleEndian.Uint32(second[4:8]), steamdeck.InputReportLen)
		}
		for seq, payload := range map[uint32][]byte{131: first, 132: second} {
			if payload[8]&0x80 == 0 || int16(binary.LittleEndian.Uint16(payload[30:32])) != 2345 {
				t.Fatalf("sequence %d payload was corrupted or stale: buttons=%#x pitch=%d", seq, payload[8], int16(binary.LittleEndian.Uint16(payload[30:32])))
			}
		}
	})

	t.Run("client EOF cancels a pending device-clock wait", func(t *testing.T) {
		deck := newDeck(t)
		dev := &gatedSteamDeckINDevice{SteamDeck: deck, entered: make(chan context.Context, 1), beforeReturn: make(chan struct{})}
		server, conn := startAsyncINTestSession(t, dev, 3085)
		writeSubmit(t, conn, 141)
		assertNoPerAttemptDeadline(t, waitContext(t, dev.entered))
		writeSubmit(t, conn, 142)
		assertNoAsyncINResponse(t, conn)
		if got := writeUnlink(t, conn, 143, 999); got != 0 {
			t.Fatalf("no-op UNLINK status = %d, want 0", got)
		}
		select {
		case <-dev.entered:
			t.Fatal("fallback Steam Deck handler entered while the first report was gated")
		default:
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		drain := server.BeginDeviceDrain(dev)
		done := make(chan struct{})
		go func() { drain.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("client EOF did not cancel and join the active and waiting Steam Deck IN requests")
		}
		assertFrame(t, deck, 0)
	})
}

func readAsyncINResponse(t *testing.T, conn net.Conn, seq uint32) []byte {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	defer conn.SetReadDeadline(time.Time{})
	var header [48]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		t.Fatalf("read RET_SUBMIT: %v", err)
	}
	if got := binary.BigEndian.Uint32(header[0:4]); got != usbip.RetSubmitCode {
		t.Fatalf("response command = %#x, want RET_SUBMIT", got)
	}
	if got := binary.BigEndian.Uint32(header[4:8]); got != seq {
		t.Fatalf("RET_SUBMIT sequence = %d, want %d", got, seq)
	}
	payloadLen := binary.BigEndian.Uint32(header[24:28])
	payload := make([]byte, payloadLen)
	if _, err := io.ReadFull(conn, payload); err != nil {
		t.Fatalf("read RET_SUBMIT payload: %v", err)
	}
	return payload
}

func readAsyncINResponseWithLength(t *testing.T, conn net.Conn, seq uint32, wantLength uint32) []byte {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	defer conn.SetReadDeadline(time.Time{})
	var header [48]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		t.Fatalf("read RET_SUBMIT: %v", err)
	}
	if got := binary.BigEndian.Uint32(header[0:4]); got != usbip.RetSubmitCode {
		t.Fatalf("response command = %#x, want RET_SUBMIT", got)
	}
	if got := binary.BigEndian.Uint32(header[4:8]); got != seq {
		t.Fatalf("RET_SUBMIT sequence = %d, want %d", got, seq)
	}
	if got := binary.BigEndian.Uint32(header[24:28]); got != wantLength {
		t.Fatalf("RET_SUBMIT actual length = %d, want %d", got, wantLength)
	}
	payload := make([]byte, wantLength)
	if _, err := io.ReadFull(conn, payload); err != nil {
		t.Fatalf("read RET_SUBMIT payload: %v", err)
	}
	return payload
}

func TestSteamDeckAuxiliaryINWaitsForDescriptorDeadline(t *testing.T) {
	endpoints := []struct {
		name   string
		ep     uint32
		length uint32
		seq    uint32
		busID  uint32
	}{
		{name: "keyboard", ep: 1, length: 8, seq: 71, busID: 3070},
		{name: "mouse", ep: 2, length: 4, seq: 72, busID: 3071},
	}
	for _, tt := range endpoints {
		t.Run(tt.name, func(t *testing.T) {
			dev := newObservedSteamDeckAuxINDevice(t, 200, 0)
			_, conn := startAsyncINTestSession(t, dev, tt.busID)
			cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: tt.seq, Dir: usbip.DirIn, Ep: tt.ep}, TransferBufferLen: tt.length}
			if err := cmd.Write(conn); err != nil {
				t.Fatalf("submit Steam Deck %s IN: %v", tt.name, err)
			}
			waitForSteamDeckAuxIN(t, dev.entered, tt.ep, "enter HandleInterruptIN")
			deadline := waitForSteamDeckAuxINDeadline(t, dev.deadlines, tt.ep)
			noResponseWindow := time.Until(deadline.Add(-20 * time.Millisecond))
			if noResponseWindow <= 0 {
				t.Fatalf("Steam Deck auxiliary endpoint %d deadline arrived before the integration check", tt.ep)
			}
			assertNoAsyncINResponseFor(t, conn, noResponseWindow)

			payload := readAsyncINResponseWithLength(t, conn, tt.seq, tt.length)
			if !bytes.Equal(payload, make([]byte, tt.length)) {
				t.Fatalf("Steam Deck %s payload = % x, want %d zero bytes", tt.name, payload, tt.length)
			}
			waitForSteamDeckAuxIN(t, dev.returned, tt.ep, "return the deadline report")
		})
	}
}

func TestSteamDeckAuxiliaryINCanBeUnlinked(t *testing.T) {
	endpoints := []struct {
		name   string
		ep     uint32
		length uint32
		seq    uint32
		unlink uint32
		busID  uint32
	}{
		{name: "keyboard", ep: 1, length: 8, seq: 81, unlink: 91, busID: 3072},
		{name: "mouse", ep: 2, length: 4, seq: 82, unlink: 92, busID: 3073},
	}
	for _, tt := range endpoints {
		t.Run(tt.name, func(t *testing.T) {
			dev := newObservedSteamDeckAuxINDevice(t, 150, 5*time.Second)
			_, conn := startAsyncINTestSession(t, dev, tt.busID)
			submit := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: tt.seq, Dir: usbip.DirIn, Ep: tt.ep}, TransferBufferLen: tt.length}
			if err := submit.Write(conn); err != nil {
				t.Fatalf("submit Steam Deck %s IN: %v", tt.name, err)
			}
			waitForSteamDeckAuxIN(t, dev.entered, tt.ep, "enter HandleInterruptIN")
			unlink := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: tt.unlink, Dir: usbip.DirIn, Ep: tt.ep}, UnlinkSeqnum: tt.seq}
			if err := unlink.Write(conn); err != nil {
				t.Fatalf("unlink Steam Deck %s IN: %v", tt.name, err)
			}
			assertAsyncINUnlinkResponses(t, conn, tt.unlink)
			waitForSteamDeckAuxIN(t, dev.returned, tt.ep, "exit after unlink cancellation")
			assertNoAsyncINResponse(t, conn)
		})
	}
}

func TestSteamDeckAuxiliaryINExitsOnManagedDrain(t *testing.T) {
	endpoints := []struct {
		name   string
		ep     uint32
		length uint32
		seq    uint32
		busID  uint32
	}{
		{name: "keyboard", ep: 1, length: 8, seq: 101, busID: 3074},
		{name: "mouse", ep: 2, length: 4, seq: 102, busID: 3075},
	}
	for _, tt := range endpoints {
		t.Run(tt.name, func(t *testing.T) {
			dev := newObservedSteamDeckAuxINDevice(t, 150, 5*time.Second)
			server, conn := startAsyncINTestSession(t, dev, tt.busID)
			cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: tt.seq, Dir: usbip.DirIn, Ep: tt.ep}, TransferBufferLen: tt.length}
			if err := cmd.Write(conn); err != nil {
				t.Fatalf("submit Steam Deck %s IN: %v", tt.name, err)
			}
			waitForSteamDeckAuxIN(t, dev.entered, tt.ep, "enter HandleInterruptIN")

			drain := server.BeginDeviceDrain(dev)
			drainDone := make(chan struct{})
			go func() { drain.Wait(); close(drainDone) }()
			select {
			case <-drainDone:
			case <-time.After(time.Second):
				t.Fatalf("managed drain did not release Steam Deck %s IN", tt.name)
			}
			waitForSteamDeckAuxIN(t, dev.returned, tt.ep, "exit after managed drain")
			assertNoLateAsyncINResponse(t, conn)
		})
	}
}

func TestSteamDeckAsyncINReturnsFreshStateForPendingRequest(t *testing.T) {
	deck, err := steamdeck.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	dev := &observedSteamDeckINDevice{
		SteamDeck: deck,
		entered:   make(chan struct{}, 4),
	}
	_, conn := startAsyncINTestSession(t, dev, 3054)

	first := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: 31, Dir: usbip.DirIn, Ep: 3}, TransferBufferLen: steamdeck.InputReportLen}
	if err := first.Write(conn); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dev.entered:
	case <-time.After(time.Second):
		t.Fatal("Steam Deck async IN worker did not reach the device")
	}
	initial := readAsyncINResponse(t, conn, 31)
	if len(initial) != steamdeck.InputReportLen {
		t.Fatalf("initial report length = %d, want %d", len(initial), steamdeck.InputReportLen)
	}
	if got := binary.LittleEndian.Uint32(initial[4:8]); got != 1 {
		t.Fatalf("initial frame = %d, want first generated report frame 1", got)
	}

	second := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: 32, Dir: usbip.DirIn, Ep: 3}, TransferBufferLen: steamdeck.InputReportLen}
	if err := second.Write(conn); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dev.entered:
	case <-time.After(time.Second):
		t.Fatal("pending Steam Deck async IN worker did not reach the device")
	}
	dev.UpdateInputState(&steamdeck.InputState{Pitch: 1234, LStickX: -2345})

	latest := readAsyncINResponse(t, conn, 32)
	if len(latest) != steamdeck.InputReportLen {
		t.Fatalf("updated report length = %d, want %d", len(latest), steamdeck.InputReportLen)
	}
	if got := binary.LittleEndian.Uint32(latest[4:8]); got != 2 {
		t.Fatalf("updated frame = %d, want second generated report frame 2", got)
	}
	if got := int16(binary.LittleEndian.Uint16(latest[30:32])); got != 1234 {
		t.Fatalf("updated gyro pitch = %d, want 1234", got)
	}
	if got := int16(binary.LittleEndian.Uint16(latest[48:50])); got != -2345 {
		t.Fatalf("updated stick X = %d, want -2345", got)
	}

	third := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: 33, Dir: usbip.DirIn, Ep: 3}, TransferBufferLen: steamdeck.InputReportLen}
	if err := third.Write(conn); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dev.entered:
	case <-time.After(time.Second):
		t.Fatal("idle Steam Deck IN did not reach the device")
	}
	idle := readAsyncINResponse(t, conn, 33)
	if len(idle) != steamdeck.InputReportLen {
		t.Fatalf("idle report length = %d, want %d", len(idle), steamdeck.InputReportLen)
	}
	if got := binary.LittleEndian.Uint32(idle[4:8]); got != 3 {
		t.Fatalf("idle frame = %d, want third generated report frame 3", got)
	}
	if got := int16(binary.LittleEndian.Uint16(idle[30:32])); got != 1234 {
		t.Fatalf("idle gyro pitch = %d, want 1234", got)
	}
	if got := int16(binary.LittleEndian.Uint16(idle[48:50])); got != -2345 {
		t.Fatalf("idle stick X = %d, want -2345", got)
	}
}

func TestManagedDrainCancelsPendingSteamDeckINWithoutLateCompletion(t *testing.T) {
	deck, err := steamdeck.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	dev := &gatedSteamDeckINDevice{SteamDeck: deck, entered: make(chan context.Context, 1), beforeReturn: make(chan struct{})}
	server, conn := startAsyncINTestSession(t, dev, 3055)

	first := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: 41, Dir: usbip.DirIn, Ep: 3}, TransferBufferLen: steamdeck.InputReportLen}
	if err := first.Write(conn); err != nil {
		t.Fatal(err)
	}
	select {
	case activeCtx := <-dev.entered:
		if _, ok := activeCtx.Deadline(); ok {
			t.Fatal("Steam Deck EP3 received a per-attempt deadline")
		}
	case <-time.After(time.Second):
		t.Fatal("active Steam Deck IN did not enter the device")
	}

	second := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: 42, Dir: usbip.DirIn, Ep: 3}, TransferBufferLen: steamdeck.InputReportLen}
	if err := second.Write(conn); err != nil {
		t.Fatal(err)
	}
	assertNoAsyncINResponse(t, conn)
	noopUnlink := usbip.CmdUnlink{Basic: usbip.HeaderBasic{Command: usbip.CmdUnlinkCode, Seqnum: 43, Dir: usbip.DirIn, Ep: 3}, UnlinkSeqnum: 999}
	if err := noopUnlink.Write(conn); err != nil {
		t.Fatalf("write no-op UNLINK: %v", err)
	}
	var unlinkResponse [48]byte
	if _, err := io.ReadFull(conn, unlinkResponse[:]); err != nil {
		t.Fatalf("read no-op RET_UNLINK: %v", err)
	}
	if got := binary.BigEndian.Uint32(unlinkResponse[:4]); got != usbip.RetUnlinkCode || binary.BigEndian.Uint32(unlinkResponse[4:8]) != 43 {
		t.Fatalf("no-op unlink response command/sequence = %#x/%d, want RET_UNLINK/43", got, binary.BigEndian.Uint32(unlinkResponse[4:8]))
	}

	drain := server.BeginDeviceDrain(dev)
	drainDone := make(chan struct{})
	go func() { drain.Wait(); close(drainDone) }()
	select {
	case <-drainDone:
	case <-time.After(time.Second):
		t.Fatal("managed drain did not cancel and join active and waiting Steam Deck IN requests")
	}
	frame, handled := deck.HandleControl(0xa1, 0x01, 0x0100, 0, steamdeck.InputReportLen, nil)
	if !handled || len(frame) != steamdeck.InputReportLen {
		t.Fatalf("Steam Deck GET_REPORT handled/length after canceled IN = %t/%d, want true/%d", handled, len(frame), steamdeck.InputReportLen)
	}
	if got := binary.LittleEndian.Uint32(frame[4:8]); got != 0 {
		t.Fatalf("Steam Deck Frame after canceled IN = %d, want 0", got)
	}
	if err := conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var response [48]byte
	n, readErr := io.ReadFull(conn, response[:])
	if n != 0 || readErr == nil || (!errors.Is(readErr, io.EOF) && !isTimeoutError(readErr)) {
		t.Fatalf("pending Steam Deck IN produced a late response or unexpected stream result: bytes=%d err=%v", n, readErr)
	}
}

func isTimeoutError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func TestManagedDeviceDrainReleasesParkedNoDataAsyncINWorker(t *testing.T) {
	dev := newImmediateINDevice(nil)
	server, conn := startAsyncINTestSession(t, dev, 3053)
	cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: 9, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 8}
	if err := cmd.Write(conn); err != nil {
		t.Fatal(err)
	}
	waitForINTransfer(t, dev)
	assertNoAsyncINResponse(t, conn)

	drain := server.BeginDeviceDrain(dev)
	drainDone := make(chan struct{})
	go func() { drain.Wait(); close(drainDone) }()
	select {
	case <-drainDone:
	case <-time.After(time.Second):
		t.Fatal("managed drain did not release the parked no-data IN worker")
	}
}

type blockingINDevice struct {
	entered    chan struct{}
	cancelled  chan struct{}
	release    chan struct{}
	exited     chan struct{}
	once       sync.Once
	descriptor rootusb.Descriptor
}

func (d *blockingINDevice) HandleTransfer(ctx context.Context, ep uint32, dir uint32, _ []byte) []byte {
	if dir != usbip.DirIn || ep != 1 {
		return nil
	}
	d.once.Do(func() { close(d.entered) })
	<-ctx.Done()
	close(d.cancelled)
	<-d.release
	close(d.exited)
	return nil
}

func (d *blockingINDevice) GetDescriptor() *rootusb.Descriptor { return &d.descriptor }

func (d *blockingINDevice) GetDeviceSpecificArgs() map[string]any { return nil }

func TestManagedDeviceDrainWaitsForAsyncINWorker(t *testing.T) {
	dev := &blockingINDevice{
		entered:   make(chan struct{}),
		cancelled: make(chan struct{}),
		release:   make(chan struct{}),
		exited:    make(chan struct{}),
		descriptor: rootusb.Descriptor{
			Device: rootusb.DeviceDescriptor{BNumConfigurations: 1, Speed: 3},
			Interfaces: []rootusb.InterfaceConfig{{
				Descriptor: rootusb.InterfaceDescriptor{BInterfaceNumber: 0, BNumEndpoints: 1},
				Endpoints:  []rootusb.EndpointDescriptor{{BEndpointAddress: 0x81, BMAttributes: 0x03, BInterval: 1}},
			}},
		},
	}
	server, conn := startAsyncINTestSession(t, dev, 3050)

	cmd := usbip.CmdSubmit{Basic: usbip.HeaderBasic{Command: usbip.CmdSubmitCode, Seqnum: 1, Dir: usbip.DirIn, Ep: 1}, TransferBufferLen: 8}
	if err := cmd.Write(conn); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dev.entered:
	case <-time.After(time.Second):
		t.Fatal("async IN worker did not start")
	}

	drain := server.BeginDeviceDrain(dev)
	drainDone := make(chan struct{})
	go func() { drain.Wait(); close(drainDone) }()
	select {
	case <-dev.cancelled:
	case <-time.After(time.Second):
		t.Fatal("async IN worker did not observe cancellation")
	}
	select {
	case <-drainDone:
		t.Fatal("drain completed before async IN worker exited")
	default:
	}
	close(dev.release)
	select {
	case <-dev.exited:
	case <-time.After(time.Second):
		t.Fatal("async IN worker did not exit")
	}
	select {
	case <-drainDone:
	case <-time.After(time.Second):
		t.Fatal("drain did not complete after async IN worker exit")
	}
}
