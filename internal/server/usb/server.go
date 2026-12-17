package usb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Alia5/VIIPER/internal/log"
	"github.com/Alia5/VIIPER/usb"
	"github.com/Alia5/VIIPER/usbip"
	"github.com/Alia5/VIIPER/virtualbus"
)

type batchingWriter struct {
	mu            sync.Mutex
	w             *bufio.Writer
	flushEvery    time.Duration
	flushAtBytes  int
	stopCh        chan struct{}
	doneCh        chan struct{}
	workerStarted bool
	closeOnce     sync.Once
	err           error
}

const (
	retSubmitHeaderSize = 0x30

	// avoid windows socket overhead while keeping latency very low.
	writeBatcherBufferSize   = 256 * 1024
	writeBatcherFlushAtBytes = 64 * 1024
)

func newBatchingWriter(dst io.Writer, bufSize int, flushEvery time.Duration, flushAtBytes int) *batchingWriter {
	if bufSize <= 0 {
		bufSize = writeBatcherBufferSize
	}
	if flushAtBytes < 0 {
		flushAtBytes = 0
	}
	if flushAtBytes > bufSize {
		flushAtBytes = bufSize
	}
	bw := &batchingWriter{
		w:            bufio.NewWriterSize(dst, bufSize),
		flushEvery:   flushEvery,
		flushAtBytes: flushAtBytes,
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	if flushEvery > 0 {
		bw.workerStarted = true
		go bw.flushLoop()
	}
	return bw
}

func (b *batchingWriter) flushLoop() {
	t := time.NewTicker(b.flushEvery)
	defer t.Stop()
	defer close(b.doneCh)
	for {
		select {
		case <-t.C:
			_ = b.Flush()
		case <-b.stopCh:
			return
		}
	}
}

func (b *batchingWriter) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return 0, b.err
	}

	n, err := b.w.Write(p)
	if err != nil {
		b.err = err
		return n, err
	}
	if b.flushAtBytes > 0 && b.w.Buffered() >= b.flushAtBytes {
		if err := b.w.Flush(); err != nil {
			b.err = err
			return n, err
		}
	}
	return n, nil
}

func (b *batchingWriter) Flush() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return b.err
	}
	if err := b.w.Flush(); err != nil {
		b.err = err
		return err
	}
	return nil
}

func (b *batchingWriter) Close() error {
	b.closeOnce.Do(func() {
		close(b.stopCh)
	})
	if b.workerStarted {
		<-b.doneCh
	}
	return b.Flush()
}

const (
	// USB standard request codes
	usbReqGetStatus        = 0x00
	usbReqClearFeature     = 0x01
	usbReqSetFeature       = 0x03
	usbReqSetAddress       = 0x05
	usbReqGetDescriptor    = 0x06
	usbReqSetDescriptor    = 0x07
	usbReqGetConfiguration = 0x08
	usbReqSetConfiguration = 0x09

	// USB descriptor types
	usbDescTypeDevice        = 0x01
	usbDescTypeConfiguration = 0x02
	usbDescTypeString        = 0x03
	usbDescTypeHID           = 0x21
	usbDescTypeHIDReport     = 0x22

	// USB request types (bmRequestType)
	usbReqTypeStandardToDevice    = 0x00
	usbReqTypeStandardToInterface = 0x81
	usbReqTypeStandardFromDevice  = 0x80
	usbReqTypeMask                = 0x60
	usbReqTypeClass               = 0x20

	// USB interface classes
	usbInterfaceClassHID = 0x03

	// HID class requests (bRequest)
	hidReqGetReport   = 0x01
	hidReqGetIdle     = 0x02
	hidReqGetProtocol = 0x03
	hidReqSetReport   = 0x09
	hidReqSetIdle     = 0x0A
	hidReqSetProtocol = 0x0B

	// HID class request types (bmRequestType)
	hidReqTypeIn  = 0xA1
	hidReqTypeOut = 0x21

	// wIndex low-byte interface selector mask.
	usbIfaceIndexMask = 0x00FF

	// USB configuration values
	usbConfigValueDefault   = 1
	usbConfigAttrBusPowered = 0x80
	usbConfigMaxPower100mA  = 50 // In units of 2mA

	// URB header field offsets
	urbHdrSize          = 0x30
	urbHdrOffsetCommand = 0x00
	urbHdrOffsetSeqnum  = 0x04
	urbHdrOffsetDevid   = 0x08
	urbHdrOffsetDir     = 0x0c
	urbHdrOffsetEp      = 0x10
	urbHdrOffsetUnlink  = 0x14
	urbHdrOffsetFlags   = 0x14
	urbHdrOffsetLength  = 0x18
	urbHdrOffsetSetup   = 0x28

	// Standard header peek size
	headerPeekSize = 8

	// BUSID buffer size for import
	busIDSize = 32

	// Error codes
	errConnReset = -104 // -ECONNRESET
)

type Server struct {
	config                      *ServerConfig
	logger                      *slog.Logger
	rawLogger                   log.RawLogger
	busses                      map[uint32]*virtualbus.VirtualBus
	busesMu                     sync.Mutex
	ready                       chan struct{}
	readyOnce                   sync.Once
	ln                          net.Listener
	transportMu                 sync.Mutex
	managedClosing              bool
	managedConnections          map[*managedConnection]struct{}
	managedConnectionWG         sync.WaitGroup
	acceptLoopDone              chan struct{}
	managedDevices              map[usb.Device]*managedDeviceTransport
	managedConnectionRegistered chan struct{}
}

type managedConnection struct {
	conn         net.Conn
	device       *managedDeviceTransport
	transportCtx context.Context
	cancel       context.CancelFunc
}

type managedDeviceState uint8

const (
	managedDeviceActive managedDeviceState = iota
	managedDeviceQuiescing
	managedDeviceDrained
)

type managedDeviceTransport struct {
	device   usb.Device
	state    managedDeviceState
	retired  bool
	bindings map[*managedConnection]struct{}
	done     chan struct{}
	doneOnce sync.Once
}

type TransportDrain struct{ done <-chan struct{} }

func (d *TransportDrain) Wait() {
	if d != nil && d.done != nil {
		<-d.done
	}
}

func New(config ServerConfig, logger *slog.Logger, rawLogger log.RawLogger) *Server {
	return &Server{
		config:                      &config,
		logger:                      logger,
		rawLogger:                   rawLogger,
		busses:                      make(map[uint32]*virtualbus.VirtualBus),
		ready:                       make(chan struct{}),
		managedConnections:          make(map[*managedConnection]struct{}),
		managedDevices:              make(map[usb.Device]*managedDeviceTransport),
		managedConnectionRegistered: make(chan struct{}, 1),
	}
}

// AddBus registers a bus with the server. If the bus number is already present,
// an error is returned.
func (s *Server) AddBus(bus *virtualbus.VirtualBus) error {
	s.busesMu.Lock()
	defer s.busesMu.Unlock()
	if bus == nil {
		return fmt.Errorf("bus is nil")
	}
	if _, ok := s.busses[bus.BusID()]; ok {
		return fmt.Errorf("bus %d already registered", bus.BusID())
	}
	s.busses[bus.BusID()] = bus
	return nil
}

// RemoveBus unregisters a bus from the server.
func (s *Server) RemoveBus(busID uint32) error {
	s.busesMu.Lock()
	bus, ok := s.busses[busID]
	if !ok {
		s.busesMu.Unlock()
		return fmt.Errorf("bus %d not found", busID)
	}

	devices := bus.Devices()
	s.busesMu.Unlock()

	if len(devices) > 0 {
		s.logger.Warn(fmt.Sprintf("Removing non-empty bus %d with %d device(s) attached; removing devices", busID, len(devices)))
		for _, dev := range devices {
			_ = bus.Remove(dev)
		}
	}

	s.busesMu.Lock()
	delete(s.busses, busID)
	s.busesMu.Unlock()

	return bus.Close()
}

// RemoveDeviceByID removes a device by busId and cancels its connections.
func (s *Server) RemoveDeviceByID(busID uint32, deviceID string) error {
	return s.removeDeviceByID(busID, deviceID, true)
}

// RemoveDeviceByIDWithoutBusCleanup removes a device without scheduling the
// empty-bus cleanup goroutine. Callers that own an explicit bus lifecycle use
// this to keep device removal and subsequent bus teardown linearizable.
func (s *Server) RemoveDeviceByIDWithoutBusCleanup(busID uint32, deviceID string) error {
	return s.removeDeviceByID(busID, deviceID, false)
}

func (s *Server) removeDeviceByID(busID uint32, deviceID string, scheduleBusCleanup bool) error {
	s.busesMu.Lock()
	bus, ok := s.busses[busID]
	s.busesMu.Unlock()

	if !ok {
		return fmt.Errorf("bus %d not found", busID)
	}
	err := bus.RemoveDeviceByID(deviceID)
	if err != nil {
		return err
	}
	if !scheduleBusCleanup {
		return nil
	}
	if s.config.DisableAutoBusCleanup {
		return nil
	}

	if emptyCtx := bus.GetBusEmptyContext(); emptyCtx != nil {
		go func() {
			slog.Debug("Started bus cleanup goroutine (RemoveDeviceByID)")
			select {
			case <-emptyCtx.Done():
				// Cancelled - a new device was added
				return
			case <-time.After(s.config.BusCleanupTimeout):
				if b := s.GetBus(busID); b != nil && len(b.Devices()) == 0 {
					if err := s.RemoveBus(busID); err != nil {
						s.logger.Error("timeout: failed to remove empty bus", "busID", busID, "error", err)
					} else {
						s.logger.Info("timeout: removed empty bus", "busID", busID)
					}
				}
			}
		}()
	} else {
		s.logger.Debug("No bus empty context; Cleaning bus immediately")
		if b := s.GetBus(busID); b != nil && len(b.Devices()) == 0 {
			if err := s.RemoveBus(busID); err != nil {
				s.logger.Error("timeout: failed to remove empty bus", "busID", busID, "error", err)
			} else {
				s.logger.Info("timeout: removed empty bus", "busID", busID)
			}
		}
	}

	return nil
}

// ListBuses returns a snapshot of active bus numbers.
func (s *Server) ListBuses() []uint32 {
	s.busesMu.Lock()
	defer s.busesMu.Unlock()
	out := make([]uint32, 0, len(s.busses))
	for k := range s.busses {
		out = append(out, k)
	}
	return out
}

// GetBus returns a bus by ID or nil if not present.
func (s *Server) GetBus(busID uint32) *virtualbus.VirtualBus {
	s.busesMu.Lock()
	defer s.busesMu.Unlock()
	return s.busses[busID]
}

func (s *Server) NextFreeBusID() uint32 {
	s.busesMu.Lock()
	defer s.busesMu.Unlock()
	var id uint32 = 1
	for {
		if _, exists := s.busses[id]; !exists {
			return id
		}
		id++
	}
}

func (s *Server) Addr() string {
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	if s.ln != nil {
		return s.ln.Addr().String()
	}
	if s.config != nil {
		return s.config.Addr
	}
	return ""
}

// ListenAndServe starts the USB-IP server and handles incoming connections.
func (s *Server) ListenAndServe() error {
	ln, err := net.Listen("tcp", s.config.Addr)
	if err != nil {
		return err
	}
	s.transportMu.Lock()
	if s.config.ManagedTransportLifecycle && s.managedClosing {
		s.transportMu.Unlock()
		_ = ln.Close()
		s.readyOnce.Do(func() { close(s.ready) })
		return net.ErrClosed
	}
	s.ln = ln
	s.config.Addr = ln.Addr().String()
	if s.config.ManagedTransportLifecycle {
		s.acceptLoopDone = make(chan struct{})
	}
	s.transportMu.Unlock()
	s.readyOnce.Do(func() { close(s.ready) })
	s.logger.Info("USBIP server listening", "addr", s.config.Addr)
	if s.config.ManagedTransportLifecycle {
		defer close(s.acceptLoopDone)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || strings.Contains(strings.ToLower(err.Error()), "use of closed network connection") {
				s.logger.Info("USBIP server stopped")
				return nil
			}
			s.logger.Error("Accept error", "error", err)
			continue
		}
		if tcpConn, ok := c.(*net.TCPConn); ok {
			if err := tcpConn.SetNoDelay(true); err != nil {
				s.logger.Warn("failed to set TCP_NODELAY", "error", err)
			}
		}
		s.logger.Info("Client connected", "remote", c.RemoteAddr())
		if s.config.ManagedTransportLifecycle {
			s.transportMu.Lock()
			if s.managedClosing {
				s.transportMu.Unlock()
				_ = c.Close()
				continue
			}
			mc := &managedConnection{conn: c}
			s.managedConnections[mc] = struct{}{}
			s.managedConnectionWG.Add(1)
			s.transportMu.Unlock()
			select {
			case s.managedConnectionRegistered <- struct{}{}:
			default:
			}
			go func(mc *managedConnection) {
				defer s.managedConnectionWG.Done()
				defer s.unbindManagedConnection(mc)
				if err := s.handleConn(mc.conn); err != nil {
					if isClientDisconnect(err) {
						s.logger.Info("Client disconnected", "error", err)
					} else {
						s.logger.Error("Connection handler error", "error", err)
					}
				}
			}(mc)
			continue
		}
		go func() {
			if err := s.handleConn(c); err != nil {
				if isClientDisconnect(err) {
					s.logger.Info("Client disconnected", "error", err)
				} else {
					s.logger.Error("Connection handler error", "error", err)
				}
			}
		}()
	}
}

// Ready returns a channel that is closed once the server has successfully bound
// to its listen address and is ready to accept connections.
func (s *Server) Ready() <-chan struct{} { return s.ready }

// Close stops the USB server by closing its listener.
func (s *Server) Close() error {
	s.transportMu.Lock()
	ln := s.ln
	if !s.config.ManagedTransportLifecycle {
		s.transportMu.Unlock()
		if ln != nil {
			return ln.Close()
		}
		return nil
	}
	s.managedClosing = true
	acceptDone := s.acceptLoopDone
	connections := make([]*managedConnection, 0, len(s.managedConnections))
	for mc := range s.managedConnections {
		connections = append(connections, mc)
	}
	s.transportMu.Unlock()

	var closeErrs []error
	if ln != nil {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			closeErrs = append(closeErrs, err)
		}
	}
	if acceptDone != nil {
		<-acceptDone
	}
	for _, mc := range connections {
		if err := mc.conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			closeErrs = append(closeErrs, err)
		}
	}
	s.managedConnectionWG.Wait()
	return errors.Join(closeErrs...)
}

func (s *Server) managedConnectionFor(conn net.Conn) *managedConnection {
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	conn = rawConn(conn)
	for mc := range s.managedConnections {
		if mc.conn == conn {
			return mc
		}
	}
	return nil
}

func (s *Server) unbindManagedConnection(mc *managedConnection) {
	s.transportMu.Lock()
	if mc.device != nil {
		dt := mc.device
		delete(dt.bindings, mc)
		s.maybeDrainDeviceLocked(dt)
		if dt.retired && len(dt.bindings) == 0 {
			delete(s.managedDevices, dt.device)
		}
	}
	delete(s.managedConnections, mc)
	s.transportMu.Unlock()
	if mc.cancel != nil {
		mc.cancel()
	}
}

func (s *Server) bindManagedConnection(conn net.Conn, dev usb.Device) error {
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	return s.bindManagedConnectionLocked(conn, dev)
}

// bindManagedConnectionByBusID resolves the requested device and reserves its
// managed transport while holding transportMu. This makes import resolution
// and binding a single lifecycle boundary with BeginDeviceDrain.
func (s *Server) bindManagedConnectionByBusID(conn net.Conn, reqBus string) (usb.Device, *usbip.ExportMeta, *usb.Descriptor, error) {
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	if s.managedClosing {
		return nil, nil, nil, net.ErrClosed
	}
	s.busesMu.Lock()
	chosen, meta, desc, ok := s.resolveImportDeviceLocked(reqBus)
	if !ok {
		s.busesMu.Unlock()
		return nil, nil, nil, fmt.Errorf("no device matches busid %s", reqBus)
	}
	if err := s.bindManagedConnectionLocked(conn, chosen); err != nil {
		s.busesMu.Unlock()
		return nil, nil, nil, fmt.Errorf("bind imported device: %w", err)
	}
	s.busesMu.Unlock()
	return chosen, meta, desc, nil
}

func (s *Server) bindManagedConnectionLocked(conn net.Conn, dev usb.Device) error {
	if s.managedClosing {
		return net.ErrClosed
	}
	mc := s.findManagedConnectionLocked(rawConn(conn))
	if mc == nil {
		return fmt.Errorf("connection is not managed")
	}
	dt := s.managedDevices[dev]
	if dt == nil {
		dt = &managedDeviceTransport{device: dev, bindings: make(map[*managedConnection]struct{}), done: make(chan struct{})}
		s.managedDevices[dev] = dt
	}
	if dt.retired || dt.state != managedDeviceActive {
		return fmt.Errorf("device transport is quiescing")
	}
	if mc.device != nil {
		return fmt.Errorf("connection already bound")
	}
	mc.device = dt
	mc.transportCtx, mc.cancel = context.WithCancel(context.Background())
	dt.bindings[mc] = struct{}{}
	return nil
}

func (s *Server) findManagedConnectionLocked(conn net.Conn) *managedConnection {
	conn = rawConn(conn)
	for mc := range s.managedConnections {
		if mc.conn == conn {
			return mc
		}
	}
	return nil
}

func rawConn(conn net.Conn) net.Conn {
	if lc, ok := conn.(*logConn); ok {
		return lc.Conn
	}
	return conn
}

func (s *Server) BeginDeviceDrain(dev usb.Device) *TransportDrain {
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	dt := s.managedDevices[dev]
	if dt == nil {
		dt = &managedDeviceTransport{device: dev, bindings: make(map[*managedConnection]struct{}), done: make(chan struct{})}
		s.managedDevices[dev] = dt
	}
	if dt.state == managedDeviceDrained {
		return &TransportDrain{done: dt.done}
	}
	if dt.state == managedDeviceQuiescing {
		return &TransportDrain{done: dt.done}
	}
	dt.state = managedDeviceQuiescing
	for mc := range dt.bindings {
		if mc.cancel != nil {
			mc.cancel()
		}
		_ = mc.conn.Close()
	}
	s.maybeDrainDeviceLocked(dt)
	return &TransportDrain{done: dt.done}
}

func (s *Server) maybeDrainDeviceLocked(dt *managedDeviceTransport) {
	if dt.state == managedDeviceQuiescing && len(dt.bindings) == 0 {
		dt.state = managedDeviceDrained
		dt.doneOnce.Do(func() { close(dt.done) })
	}
}

func (s *Server) ForgetDeviceTransport(dev usb.Device) {
	s.transportMu.Lock()
	if dt := s.managedDevices[dev]; dt != nil {
		dt.retired = true
		if len(dt.bindings) == 0 {
			dt.state = managedDeviceDrained
			dt.doneOnce.Do(func() { close(dt.done) })
			delete(s.managedDevices, dev)
		} else {
			dt.state = managedDeviceQuiescing
		}
	}
	s.transportMu.Unlock()
}

func (s *Server) DeviceTransportCanAccept(dev usb.Device) bool {
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	dt := s.managedDevices[dev]
	return dt == nil || dt.state == managedDeviceActive
}

// GetListenPort extracts and returns the port number from the server's listen address.
func (s *Server) GetListenPort() uint16 {
	addr := s.Addr()
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return 0
	}
	return uint16(port)
}

// --

func (s *Server) handleConn(conn net.Conn) error {
	defer conn.Close() //nolint:errcheck
	conn = &logConn{Conn: conn, s: s}
	if err := conn.SetDeadline(time.Now().Add(s.config.ConnectionTimeout)); err != nil {
		s.logger.Warn("Failed to set deadline", "error", err)
	}

	// Peek first 8 bytes to determine management op or URB stream.
	var hdrBuf [headerPeekSize]byte
	if err := usbip.ReadExactly(conn, hdrBuf[:]); err != nil {
		return fmt.Errorf("read header: %w", err)
	}

	ver := binary.BigEndian.Uint16(hdrBuf[0:2])
	code := binary.BigEndian.Uint16(hdrBuf[2:4])

	if ver == usbip.Version && (code == usbip.OpReqDevlist || code == usbip.OpReqImport) {
		switch code {
		case usbip.OpReqDevlist:
			s.logger.Info("OP_REQ_DEVLIST")
			return s.handleDevList(conn)
		case usbip.OpReqImport:
			var dev usb.Device
			var err error
			if s.config.ManagedTransportLifecycle {
				dev, err = s.handleManagedImport(conn)
			} else {
				dev, err = s.handleImport(conn)
			}
			if err != nil {
				return fmt.Errorf("handle import: %w", err)
			}
			return s.handleUrbStream(conn, dev)
		}
	}

	return fmt.Errorf("protocol violation: client sent URB data without OP_REQ_IMPORT")
}

func (s *Server) handleDevList(conn net.Conn) error {
	_ = conn.SetDeadline(time.Time{})
	var buf bytes.Buffer
	rep := usbip.MgmtHeader{Version: usbip.Version, Command: usbip.OpRepDevlist, Status: 0}
	_ = rep.Write(&buf)
	metas := s.getAllDeviceMetas()
	n := uint32(len(metas))
	dlh := usbip.DevListReplyHeader{NDevices: n}
	_ = dlh.Write(&buf)
	for _, m := range metas {
		desc := m.Dev.GetDescriptor()
		meta := m.Meta

		exp := usbip.ExportedDevice{
			ExportMeta:          meta,
			Speed:               desc.Device.Speed,
			IDVendor:            desc.Device.IDVendor,
			IDProduct:           desc.Device.IDProduct,
			BcdDevice:           desc.Device.BcdDevice,
			BDeviceClass:        desc.Device.BDeviceClass,
			BDeviceSubClass:     desc.Device.BDeviceSubClass,
			BDeviceProtocol:     desc.Device.BDeviceProtocol,
			BConfigurationValue: usbConfigValueDefault,
			BNumConfigurations:  desc.Device.BNumConfigurations,
			BNumInterfaces:      desc.NumInterfaces(),
		}

		for _, iface := range descriptorListInterfaces(desc) {
			exp.Interfaces = append(exp.Interfaces, usbip.InterfaceDesc{
				Class:    iface.Descriptor.BInterfaceClass,
				SubClass: iface.Descriptor.BInterfaceSubClass,
				Protocol: iface.Descriptor.BInterfaceProtocol,
			})
		}
		_ = exp.WriteDevlist(&buf)
	}
	if _, err := conn.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("write devlist: %w", err)
	}
	return nil
}

func (s *Server) handleImport(conn net.Conn) (usb.Device, error) {
	chosen, meta, desc, err := s.readImportDevice(conn)
	if err != nil {
		return nil, err
	}
	if err := s.writeImportReply(conn, meta, desc); err != nil {
		return nil, err
	}
	return chosen, nil
}

func (s *Server) handleManagedImport(conn net.Conn) (usb.Device, error) {
	reqBus, err := s.readImportBusID(conn)
	if err != nil {
		return nil, err
	}
	chosen, meta, desc, err := s.bindManagedConnectionByBusID(conn, reqBus)
	if err != nil {
		return nil, err
	}
	if err := s.writeImportReply(conn, meta, desc); err != nil {
		return nil, err
	}
	return chosen, nil
}

func (s *Server) readImportDevice(conn net.Conn) (usb.Device, *usbip.ExportMeta, *usb.Descriptor, error) {
	reqBus, err := s.readImportBusID(conn)
	if err != nil {
		return nil, nil, nil, err
	}
	chosen, chosenMeta, chosenDesc, ok := s.resolveImportDevice(reqBus)
	if !ok {
		return nil, nil, nil, fmt.Errorf("no device matches busid %s", reqBus)
	}
	return chosen, chosenMeta, chosenDesc, nil
}

func (s *Server) readImportBusID(conn net.Conn) (string, error) {
	var rest [busIDSize]byte
	if err := usbip.ReadExactly(conn, rest[:]); err != nil {
		return "", fmt.Errorf("read import busid: %w", err)
	}
	end := bytes.IndexByte(rest[:], 0)
	if end < 0 {
		end = len(rest)
	}
	reqBus := string(rest[:end])
	s.logger.Info("Import request", "busid", reqBus)
	return reqBus, nil
}

func (s *Server) resolveImportDevice(reqBus string) (usb.Device, *usbip.ExportMeta, *usb.Descriptor, bool) {
	s.busesMu.Lock()
	defer s.busesMu.Unlock()
	return s.resolveImportDeviceLocked(reqBus)
}

func (s *Server) resolveImportDeviceLocked(reqBus string) (usb.Device, *usbip.ExportMeta, *usb.Descriptor, bool) {
	var chosen usb.Device
	var chosenMeta *usbip.ExportMeta
	var chosenDesc *usb.Descriptor
	for _, bus := range s.busses {
		for _, m := range bus.GetAllDeviceMetas() {
			meta := m.Meta
			end := bytes.IndexByte(meta.USBBusID[:], 0)
			if end < 0 {
				end = len(meta.USBBusID)
			}
			bid := string(meta.USBBusID[:end])
			if bid == reqBus {
				chosen = m.Dev
				chosenMeta = &meta
				chosenDesc = m.Dev.GetDescriptor()
				return chosen, chosenMeta, chosenDesc, true
			}
		}
	}
	return chosen, chosenMeta, chosenDesc, chosen != nil && chosenMeta != nil && chosenDesc != nil
}

func (s *Server) writeImportReply(conn net.Conn, chosenMeta *usbip.ExportMeta, chosenDesc *usb.Descriptor) error {
	var buf bytes.Buffer
	rep := usbip.MgmtHeader{Version: usbip.Version, Command: usbip.OpRepImport, Status: 0}
	_ = rep.Write(&buf)
	exp := usbip.ExportedDevice{
		ExportMeta:          *chosenMeta,
		Speed:               chosenDesc.Device.Speed,
		IDVendor:            chosenDesc.Device.IDVendor,
		IDProduct:           chosenDesc.Device.IDProduct,
		BcdDevice:           chosenDesc.Device.BcdDevice,
		BDeviceClass:        chosenDesc.Device.BDeviceClass,
		BDeviceSubClass:     chosenDesc.Device.BDeviceSubClass,
		BDeviceProtocol:     chosenDesc.Device.BDeviceProtocol,
		BConfigurationValue: usbConfigValueDefault,
		BNumConfigurations:  chosenDesc.Device.BNumConfigurations,
		BNumInterfaces:      chosenDesc.NumInterfaces(),
	}
	for _, iface := range descriptorListInterfaces(chosenDesc) {
		exp.Interfaces = append(exp.Interfaces, usbip.InterfaceDesc{
			Class:    iface.Descriptor.BInterfaceClass,
			SubClass: iface.Descriptor.BInterfaceSubClass,
			Protocol: iface.Descriptor.BInterfaceProtocol,
		})
	}
	_ = exp.WriteImport(&buf)
	if _, err := conn.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("write import reply failed: %w", err)
	}
	return nil
}

// getAllDeviceMetas aggregates device metas from all registered busses.
func (s *Server) getAllDeviceMetas() []virtualbus.DeviceMeta {
	s.busesMu.Lock()
	defer s.busesMu.Unlock()
	out := []virtualbus.DeviceMeta{}
	for _, b := range s.busses {
		out = append(out, b.GetAllDeviceMetas()...)
	}
	return out
}

type logConn struct {
	net.Conn
	s *Server
}

func (lc *logConn) Read(p []byte) (int, error) {
	n, err := lc.Conn.Read(p)
	if n > 0 && lc.s.rawLogger != nil {
		lc.s.rawLogger.Log(true, p[:n])
	}
	return n, err
}

func (lc *logConn) Write(p []byte) (int, error) {
	n, err := lc.Conn.Write(p)
	if n > 0 && lc.s.rawLogger != nil {
		lc.s.rawLogger.Log(false, p[:n])
	}
	return n, err
}

type inJob struct {
	seq      uint32
	ep       uint32
	ctx      context.Context
	cancel   context.CancelFunc
	interval time.Duration
}

type inEndpointWorker struct {
	jobs    chan inJob
	replyMu sync.Mutex
}

func startINEndpointWorker(streamDone <-chan struct{}, wg *sync.WaitGroup, run func(inJob, []byte, *sync.Mutex)) *inEndpointWorker {
	worker := &inEndpointWorker{jobs: make(chan inJob)}
	wg.Add(1)
	go func() {
		defer wg.Done()
		var report [64]byte
		for {
			select {
			case job := <-worker.jobs:
				run(job, report[:], &worker.replyMu)
			case <-streamDone:
				return
			}
		}
	}()
	return worker
}

func (w *inEndpointWorker) tryDispatch(job inJob) bool {
	select {
	case w.jobs <- job:
		return true
	default:
		return false
	}
}

func (s *Server) handleUrbStream(conn net.Conn, dev usb.Device) error {
	_ = conn.SetDeadline(time.Time{})

	var writer io.Writer
	var bw *batchingWriter
	if s.config.WriteBatchFlushInterval > 0 {
		bw = newBatchingWriter(conn, writeBatcherBufferSize, s.config.WriteBatchFlushInterval, writeBatcherFlushAtBytes)
		writer = bw
		defer func() { _ = bw.Close() }()
	} else {
		writer = conn
	}

	var owningBus *virtualbus.VirtualBus
	s.busesMu.Lock()
	for _, b := range s.busses {
		devices := b.Devices()
		if slices.Contains(devices, dev) {
			owningBus = b
		}
		if owningBus != nil {
			break
		}
	}
	s.busesMu.Unlock()
	if owningBus == nil {
		return fmt.Errorf("device does not belong to any bus")
	}

	ctx := owningBus.GetDeviceContext(dev)
	if ctx == nil {
		return fmt.Errorf("no device context available from bus")
	}
	var outputDiagnostics *dualSenseOutputDiagnostics
	if enableDualSenseOutputDiagnostics && isDualSenseEdgeDescriptor(dev.GetDescriptor()) {
		outputDiagnostics = newDualSenseOutputDiagnostics(s.logger)
	}
	if outputDiagnostics != nil {
		defer outputDiagnostics.finish()
	}
	if mc := s.managedConnectionFor(conn); mc != nil && mc.transportCtx != nil {
		streamCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(mc.transportCtx, cancel)
		defer func() { cancel(); stop() }()
		ctx = streamCtx
	}

	var writeMu sync.Mutex
	retOut := make([]byte, retSubmitHeaderSize, retSubmitHeaderSize+64)
	writeRet := func(seq, actualLen uint32, respData []byte, flush bool) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		ret := usbip.RetSubmit{
			Basic:           usbip.HeaderBasic{Command: usbip.RetSubmitCode, Seqnum: seq, Devid: 0, Dir: 0, Ep: 0},
			Status:          0,
			ActualLength:    actualLen,
			StartFrame:      0,
			NumberOfPackets: 0,
			ErrorCount:      0,
		}
		ret.Encode(retOut[:retSubmitHeaderSize])
		retOut = append(retOut[:retSubmitHeaderSize], respData...)
		if _, err := writer.Write(retOut); err != nil {
			return fmt.Errorf("write RET_SUBMIT: %w", err)
		}
		if flush && bw != nil {
			if err := bw.Flush(); err != nil {
				return fmt.Errorf("flush response: %w", err)
			}
		}
		return nil
	}

	var pendingMu sync.Mutex
	pending := map[uint32]context.CancelFunc{}
	var workerWG sync.WaitGroup
	streamDone := make(chan struct{})
	defer func() {
		// This later defer joins workers before the earlier batchingWriter.Close defer runs.
		close(streamDone)
		var cancels []context.CancelFunc
		pendingMu.Lock()
		for _, cancel := range pending {
			cancels = append(cancels, cancel)
		}
		pendingMu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
		workerWG.Wait()
	}()

	endpoints := map[uint32]*inEndpointWorker{}
	bufferDev, supportsBuffer := dev.(usb.InterruptInBufferDevice)

	runIN := func(job inJob, scratch []byte, replyMu *sync.Mutex) {
		defer job.cancel()
		var respData []byte
		for {
			if supportsBuffer {
				replyMu.Lock()
				if job.ctx.Err() != nil {
					replyMu.Unlock()
					return
				}
			}

			attemptCtx, attemptCancel := job.ctx, context.CancelFunc(func() {})
			if job.interval > 0 {
				attemptCtx, attemptCancel = context.WithTimeout(job.ctx, job.interval)
			}
			if supportsBuffer {
				respData = bufferDev.HandleInterruptIN(attemptCtx, job.ep, scratch)
			} else {
				respData = s.processSubmit(attemptCtx, dev, job.ep, usbip.DirIn, nil, nil)
			}
			expired := respData == nil && errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
			attemptCancel()

			if job.ctx.Err() != nil {
				if supportsBuffer {
					replyMu.Unlock()
				}
				return
			}
			if respData != nil {
				break
			}
			if supportsBuffer {
				replyMu.Unlock()
			}
			if expired {
				// No new device data at this poll deadline: keep the original URB pending.
				continue
			}
			// Device answered "no data" without blocking.
			<-job.ctx.Done()
			return
		}

		pendingMu.Lock()
		_, live := pending[job.seq]
		if live {
			delete(pending, job.seq)
		}
		pendingMu.Unlock()
		if !live {
			if supportsBuffer {
				replyMu.Unlock()
			}
			return
		}

		err := writeRet(job.seq, uint32(len(respData)), respData, true)
		if supportsBuffer {
			replyMu.Unlock()
		}
		if err != nil {
			if isClientDisconnect(err) {
				s.logger.Debug("URB completion after disconnect", "seq", job.seq, "error", err)
			} else {
				s.logger.Error("write async RET_SUBMIT", "seq", job.seq, "error", err)
			}
		}
	}

	var outPayloadScratch []byte

	for {
		// Check cancellation between URBs without delaying buffered requests.
		select {
		case <-ctx.Done():
			s.logger.Info("device removed, closing URB stream")
			if s.config.DisableAutoBusCleanup {
				return nil
			}
			busID := owningBus.BusID()
			if emptyCtx := owningBus.GetBusEmptyContext(); emptyCtx != nil {
				go func() {
					slog.Debug("Started bus cleanup goroutine (HandleUrbStream ctx.Done)")
					select {
					case <-emptyCtx.Done():
						// Cancelled - a new device was added
						return
					case <-time.After(s.config.BusCleanupTimeout):
						if b := s.GetBus(busID); b != nil && len(b.Devices()) == 0 {
							if err := s.RemoveBus(busID); err != nil {
								s.logger.Error("timeout: failed to remove empty bus", "busID", busID, "error", err)
							} else {
								s.logger.Info("timeout: removed empty bus", "busID", busID)
							}
						}
					}
				}()
			} else {
				s.logger.Debug("No bus empty context; Cleaning bus immediately")
				if b := s.GetBus(busID); b != nil && len(b.Devices()) == 0 {
					if err := s.RemoveBus(busID); err != nil {
						s.logger.Error("timeout: failed to remove empty bus", "busID", busID, "error", err)
					} else {
						s.logger.Info("timeout: removed empty bus", "busID", busID)
					}
				}
			}
			return nil
		default:
		}

		var hdr [urbHdrSize]byte
		if err := usbip.ReadExactly(conn, hdr[:]); err != nil {
			return fmt.Errorf("read URB header: %w", err)
		}
		cmd := binary.BigEndian.Uint32(hdr[urbHdrOffsetCommand : urbHdrOffsetCommand+4])
		seq := binary.BigEndian.Uint32(hdr[urbHdrOffsetSeqnum : urbHdrOffsetSeqnum+4])
		dir := binary.BigEndian.Uint32(hdr[urbHdrOffsetDir : urbHdrOffsetDir+4])
		ep := binary.BigEndian.Uint32(hdr[urbHdrOffsetEp : urbHdrOffsetEp+4])
		if cmd == usbip.CmdUnlinkCode {
			unlinkSeq := binary.BigEndian.Uint32(hdr[urbHdrOffsetUnlink : urbHdrOffsetUnlink+4])
			s.logger.Debug("USBIP_CMD_UNLINK", "seq", seq, "unlink", unlinkSeq)
			pendingMu.Lock()
			cancel, found := pending[unlinkSeq]
			if found {
				delete(pending, unlinkSeq)
			}
			pendingMu.Unlock()
			// -ECONNRESET signals the URB was unlinked before completion;
			// status 0 means it already completed normally.
			status := int32(0)
			if found {
				cancel()
				status = errConnReset
			}
			ret := usbip.RetUnlink{Basic: usbip.HeaderBasic{Command: usbip.RetUnlinkCode, Seqnum: seq, Devid: 0, Dir: 0, Ep: 0}, Status: status}
			writeMu.Lock()
			_ = ret.Write(writer)
			if bw != nil {
				_ = bw.Flush()
			}
			writeMu.Unlock()
			continue
		}
		if cmd != usbip.CmdSubmitCode {
			devid := binary.BigEndian.Uint32(hdr[urbHdrOffsetDevid : urbHdrOffsetDevid+4])
			return fmt.Errorf("unsupported cmd %d (seq=%d, devid=%d)", cmd, seq, devid)
		}
		xferLen := binary.BigEndian.Uint32(hdr[urbHdrOffsetLength : urbHdrOffsetLength+4])
		setup := hdr[urbHdrOffsetSetup:urbHdrSize]

		var outPayload []byte
		if dir == usbip.DirOut && xferLen > 0 {
			if cap(outPayloadScratch) < int(xferLen) {
				outPayloadScratch = make([]byte, xferLen)
			}
			outPayload = outPayloadScratch[:xferLen]
			if err := usbip.ReadExactly(conn, outPayload); err != nil {
				return fmt.Errorf("read OUT payload: %w", err)
			}
		}
		if outputDiagnostics != nil {
			if source, ok := dualSenseOutputSourceForTransfer(dir, ep, setup, outPayload); ok {
				outputDiagnostics.observe(source, outPayload)
			}
		}
		if dir == usbip.DirIn && ep != 0 {
			urbCtx, urbCancel := context.WithCancel(ctx)
			pendingMu.Lock()
			pending[seq] = urbCancel
			pendingMu.Unlock()
			job := inJob{seq: seq, ep: ep, ctx: urbCtx, cancel: urbCancel, interval: interruptINWaitDuration(dev, ep)}
			endpoint := endpoints[ep]
			if endpoint == nil {
				endpoint = startINEndpointWorker(streamDone, &workerWG, runIN)
				endpoints[ep] = endpoint
			}
			if !endpoint.tryDispatch(job) {
				workerWG.Add(1)
				go func(job inJob) {
					defer workerWG.Done()
					var report [64]byte
					runIN(job, report[:], &endpoint.replyMu)
				}(job)
			}
			continue
		}

		// EP0 and OUT transfers never block and are handled in order.
		respData := s.processSubmit(ctx, dev, ep, dir, setup, outPayload)
		actualLen := uint32(len(respData))
		if dir == usbip.DirOut {
			actualLen = uint32(len(outPayload))
			respData = nil
		}
		if err := writeRet(seq, actualLen, respData, ep == 0); err != nil {
			return err
		}
	}
}

type interruptINWaitBudget interface {
	InterruptINWaitBudget(ep uint32) time.Duration
}

type deviceOwnedInterruptINWait interface {
	DeviceOwnsInterruptINWait(ep uint32) bool
}

func interruptINWaitDuration(dev usb.Device, ep uint32) time.Duration {
	if d, ok := dev.(deviceOwnedInterruptINWait); ok && d.DeviceOwnsInterruptINWait(ep) {
		return 0
	}
	if d, ok := dev.(interruptINWaitBudget); ok {
		if wait := d.InterruptINWaitBudget(ep); wait > 0 {
			return wait
		}
	}
	return endpointInterval(dev.GetDescriptor(), ep)
}

func endpointInterval(desc *usb.Descriptor, ep uint32) time.Duration {
	epAddr := uint8(ep) | 0x80
	for i := range desc.Interfaces {
		for _, epDesc := range desc.Interfaces[i].Endpoints {
			if epDesc.BEndpointAddress != epAddr || epDesc.BMAttributes&0x03 != 0x03 {
				continue
			}
			return time.Duration(epDesc.BInterval) * time.Millisecond
		}
	}
	return 0
}

// isClientDisconnect tests whether an error represents a normal client
// disconnect (EOF, ECONNRESET, broken pipe, or the Windows WSAECONNRESET
// translated error). We treat those as normal client disconnects and log
// them at Info level instead of Error.
func isClientDisconnect(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		switch t := opErr.Err.(type) {
		case syscall.Errno:
			if t == syscall.ECONNRESET || t == syscall.EPIPE {
				return true
			}
		}
	}
	e := strings.ToLower(err.Error())
	if strings.Contains(e, "connection reset by peer") || strings.Contains(e, "forcibly closed") || strings.Contains(e, "an existing connection was forcibly closed") || strings.Contains(e, "aborted") {
		return true
	}
	return false
}

func (s *Server) processSubmit(ctx context.Context, dev usb.Device, ep uint32, dir uint32, setup []byte, out []byte) []byte {
	if ep != 0 {
		return dev.HandleTransfer(ctx, ep, dir, out)
	}
	if len(setup) != 8 {
		s.logger.Debug("EP0 submit with invalid setup size", "setupLen", len(setup), "setup", setup)
		return nil
	}
	bm := setup[0]
	breq := setup[1]
	wValue := binary.LittleEndian.Uint16(setup[2:4])
	wIndex := binary.LittleEndian.Uint16(setup[4:6])
	wLength := binary.LittleEndian.Uint16(setup[6:8])

	if breq == usbReqGetStatus {
		return []byte{0x00, 0x00}
	}
	if breq == usbReqSetAddress && bm == usbReqTypeStandardToDevice {
		return nil
	}
	if breq == usbReqSetConfiguration && bm == usbReqTypeStandardToDevice {
		return nil
	}
	if breq == usbReqGetConfiguration && bm == usbReqTypeStandardFromDevice {
		return []byte{0x01}
	}

	desc := dev.GetDescriptor()

	if breq == usbReqGetDescriptor && bm == usbReqTypeStandardFromDevice {
		dtype := uint8(wValue >> 8)
		dindex := uint8(wValue & 0xff)
		var data []byte
		switch dtype {
		case usbDescTypeDevice:
			data = desc.Bytes()
		case usbDescTypeConfiguration:
			data = s.buildConfigDescriptor(desc)
		case usbDescTypeString:
			if dindex == 0xEE && desc.MicrosoftOS10 != nil {
				data = desc.MicrosoftOS10.StringDescriptor()
			} else if s, ok := desc.Strings[dindex]; ok {
				data = usb.EncodeStringDescriptor(s)
			}
		}
		if len(data) == 0 {
			return nil
		}
		if int(wLength) < len(data) {
			return data[:wLength]
		}
		return data
	}

	if desc.MicrosoftOS10 != nil &&
		(bm == 0xC0 || bm == 0xC1) &&
		(breq == desc.MicrosoftOS10.EffectiveVendorCode() ||
			wIndex == 0x0004 || wIndex == 0x0005) {
		if data, ok := desc.MicrosoftOS10.ControlResponse(wValue, wIndex); ok {
			if int(wLength) < len(data) {
				return data[:wLength]
			}
			return data
		}
	}

	if breq == usbReqGetDescriptor && bm == usbReqTypeStandardToInterface {
		dtype := uint8(wValue >> 8)
		iface := uint8(wIndex & 0xff)
		var data []byte
		if ifaceConf, ok := desc.Interface(iface); ok {
			if ifaceConf.HID != nil {
				switch dtype {
				case usbDescTypeHID:
					d, err := ifaceConf.HID.DescriptorBytes()
					if err != nil {
						s.logger.Error("failed to build HID descriptor", "iface", iface, "error", err)
						return nil
					}
					data = []byte(d)
				case usbDescTypeHIDReport:
					d, err := ifaceConf.HID.ReportBytes()
					if err != nil {
						s.logger.Error("failed to build HID report descriptor", "iface", iface, "error", err)
						return nil
					}
					data = []byte(d)
				}
			}
			if len(data) == 0 {
				for _, cd := range ifaceConf.ClassDescriptors {
					if cd.DescriptorType == dtype {
						data = []byte(cd.Bytes())
						break
					}
				}
			}
		}
		if len(data) == 0 {
			return nil
		}
		if int(wLength) < len(data) {
			return data[:wLength]
		}
		return data
	}

	if cd, ok := dev.(usb.ControlDevice); ok {
		if resp, handled := cd.HandleControl(bm, breq, wValue, wIndex, wLength, out); handled {
			if resp == nil {
				return nil
			}
			if int(wLength) < len(resp) {
				return resp[:wLength]
			}
			return resp
		}
	}

	if iface := int(wIndex & usbIfaceIndexMask); iface >= 0 && iface < len(desc.Interfaces) {
		if desc.Interfaces[iface].Descriptor.BInterfaceClass == usbInterfaceClassHID {
			switch {
			case bm == hidReqTypeIn && breq == hidReqGetIdle:
				return []byte{0x00}
			case bm == hidReqTypeOut && breq == hidReqSetIdle:
				return nil
			case bm == hidReqTypeIn && breq == hidReqGetProtocol:
				return []byte{0x01}
			case bm == hidReqTypeOut && breq == hidReqSetProtocol:
				return nil
			case (bm == hidReqTypeIn || bm == hidReqTypeOut) && (breq == hidReqGetReport || breq == hidReqSetReport):
				return nil
			}
		}
	}

	if (bm & usbReqTypeMask) != usbReqTypeClass {
		s.logger.Debug("EP0 control unhandled", "bmRequestType", bm, "bRequest", breq, "wValue", wValue, "wIndex", wIndex, "wLength", wLength)
	}

	return nil
}

func (s *Server) buildConfigDescriptor(desc *usb.Descriptor) []byte {
	var b bytes.Buffer
	configValue := desc.Configuration.BConfigurationValue
	if configValue == 0 {
		configValue = usbConfigValueDefault
	}
	attrs := desc.Configuration.BMAttributes
	if attrs == 0 {
		attrs = usbConfigAttrBusPowered
	}
	maxPower := desc.Configuration.BMaxPower
	if maxPower == 0 {
		maxPower = usbConfigMaxPower100mA
	}
	h := usb.ConfigHeader{
		WTotalLength:        0, // to be patched
		BNumInterfaces:      desc.NumInterfaces(),
		BConfigurationValue: configValue,
		IConfiguration:      desc.Configuration.IConfiguration,
		BMAttributes:        attrs,
		BMaxPower:           maxPower,
	}
	h.Write(&b)
	for _, iface := range desc.Interfaces {
		for _, iad := range desc.Associations {
			if iad.BFirstInterface == iface.Descriptor.BInterfaceNumber && iface.Descriptor.BAlternateSetting == 0 {
				iad.Write(&b)
			}
		}
		iface.Descriptor.Write(&b)
		if iface.HID != nil {
			hd, err := iface.HID.DescriptorBytes()
			if err != nil {
				s.logger.Error("failed to build HID descriptor", "iface", iface.Descriptor.BInterfaceNumber, "error", err)
				// Stall/return minimal config descriptor.
				return nil
			}
			b.Write([]byte(hd))
		}
		for _, cd := range iface.ClassDescriptors {
			b.Write([]byte(cd.Bytes()))
		}
		for _, ep := range iface.Endpoints {
			ep.Write(&b)
			for _, cd := range ep.ClassDescriptors {
				b.Write([]byte(cd.Bytes()))
			}
		}
	}

	data := b.Bytes()
	binary.LittleEndian.PutUint16(data[2:4], uint16(len(data)))
	return data
}

func descriptorListInterfaces(desc *usb.Descriptor) []usb.InterfaceConfig {
	out := make([]usb.InterfaceConfig, 0, desc.NumInterfaces())
	seen := map[uint8]struct{}{}
	for _, iface := range desc.Interfaces {
		n := iface.Descriptor.BInterfaceNumber
		if _, ok := seen[n]; ok || iface.Descriptor.BAlternateSetting != 0 {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, iface)
	}
	for _, iface := range desc.Interfaces {
		n := iface.Descriptor.BInterfaceNumber
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, iface)
	}
	return out
}
