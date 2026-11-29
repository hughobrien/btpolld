// Package bluez talks to BLE devices through BlueZ, over the system D-Bus:
// read a GATT characteristic or send a command to one (find the device,
// scanning if BlueZ has not seen it, connect, read or write, disconnect), and
// listen to advertisements.
package bluez

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	service     = "org.bluez"
	adapterIf   = "org.bluez.Adapter1"
	deviceIf    = "org.bluez.Device1"
	charIf      = "org.bluez.GattCharacteristic1"
	objManager  = "org.freedesktop.DBus.ObjectManager"
	propsIf     = "org.freedesktop.DBus.Properties"
	pollEvery   = 250 * time.Millisecond
	disconnectT = 5 * time.Second
)

// objects is what ObjectManager.GetManagedObjects returns.
type objects = map[dbus.ObjectPath]map[string]map[string]dbus.Variant

// Client talks to BlueZ.
type Client struct {
	conn *dbus.Conn
}

// Dial connects to the system bus.
func Dial() (*Client, error) {
	c, err := dbus.ConnectSystemBus()
	if err != nil {
		return nil, fmt.Errorf("system bus: %w", err)
	}
	return &Client{conn: c}, nil
}

// Close releases the bus connection.
func (c *Client) Close() error { return c.conn.Close() }

// ErrUnresponsive marks a Read whose first call to bluetoothd, listing its
// objects, took the whole timeout. That call involves no device (busctl gets
// it back in about 2 s on a Pi Zero W), so it means bluetoothd is stuck, not
// that the device is away.
var ErrUnresponsive = errors.New("bluetoothd did not answer")

func (c *Client) managed(ctx context.Context) (objects, error) {
	var o objects
	err := c.conn.Object(service, "/").CallWithContext(ctx, objManager+".GetManagedObjects", 0).Store(&o)
	return o, err
}

// Session is one connection to a device.
type Session interface {
	// Read reads the characteristic with the given UUID.
	Read(ctx context.Context, uuid string) ([]byte, error)
	// Command writes cmd to the characteristic with the given UUID and waits
	// for the first indication or notification on it that starts with cmd's
	// first byte, which it returns whole.
	Command(ctx context.Context, uuid string, cmd []byte) ([]byte, error)
	// Subscribe turns on notifications (or indications) from the
	// characteristic with the given UUID and sends each value that arrives,
	// in order, until stop is called. Call stop in every case where err is
	// nil; the channel closes then, or if the bus connection does.
	Subscribe(ctx context.Context, uuid string) (vals <-chan []byte, stop func(), err error)
}

// Session connects to the device at mac (as 00:11:22:33:44:55), scanning
// first if BlueZ does not know it, calls fn and disconnects. ctx bounds the
// connecting; fn's calls take their own.
func (c *Client) Session(ctx context.Context, mac string, fn func(Session) error) error {
	s, done, err := c.open(ctx, mac)
	defer done()
	if err != nil {
		return err
	}
	return fn(s)
}

type session struct {
	c    *Client
	dev  dbus.ObjectPath
	objs objects
}

func (s *session) char(uuid string) (dbus.ObjectPath, error) {
	ch, ok := findCharacteristic(s.objs, s.dev, uuid)
	if !ok {
		return "", fmt.Errorf("device has no characteristic %s", uuid)
	}
	return ch, nil
}

func (s *session) Read(ctx context.Context, uuid string) (val []byte, err error) {
	ch, err := s.char(uuid)
	if err != nil {
		return nil, err
	}
	err = s.c.conn.Object(service, ch).CallWithContext(ctx, charIf+".ReadValue", 0, map[string]dbus.Variant{}).Store(&val)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", uuid, err)
	}
	return val, nil
}

func (s *session) Command(ctx context.Context, uuid string, cmd []byte) ([]byte, error) {
	if len(cmd) == 0 {
		return nil, errors.New("empty command")
	}
	vals, stop, err := s.Subscribe(ctx, uuid)
	if err != nil {
		return nil, err
	}
	defer stop()
	ch, _ := s.char(uuid)
	if err := s.c.conn.Object(service, ch).CallWithContext(ctx, charIf+".WriteValue", 0, cmd, map[string]dbus.Variant{}).Err; err != nil {
		return nil, fmt.Errorf("write %s: %w", uuid, err)
	}
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("no reply on %s: %w", uuid, ctx.Err())
		case v, ok := <-vals:
			if !ok {
				return nil, errors.New("no reply: bus connection closed")
			}
			if len(v) > 0 && v[0] == cmd[0] {
				return v, nil
			}
		}
	}
}

func (s *session) Subscribe(ctx context.Context, uuid string) (<-chan []byte, func(), error) {
	ch, err := s.char(uuid)
	if err != nil {
		return nil, nil, err
	}
	c := s.c
	sigs := make(chan *dbus.Signal, 256)
	c.conn.Signal(sigs)
	match := []dbus.MatchOption{
		dbus.WithMatchObjectPath(ch),
		dbus.WithMatchInterface(propsIf),
		dbus.WithMatchMember("PropertiesChanged"),
	}
	o := c.conn.Object(service, ch)
	var cleanup []func()
	stop := func() {
		for i := len(cleanup) - 1; i >= 0; i-- {
			cleanup[i]()
		}
		cleanup = nil
	}
	bg := func(f func(context.Context)) func() {
		return func() {
			bctx, cancel := context.WithTimeout(context.Background(), disconnectT)
			defer cancel()
			f(bctx)
		}
	}
	cleanup = append(cleanup, func() { c.conn.RemoveSignal(sigs) })
	if err := c.conn.AddMatchSignalContext(ctx, match...); err != nil {
		stop()
		return nil, nil, fmt.Errorf("watch %s: %w", uuid, err)
	}
	cleanup = append(cleanup, bg(func(bctx context.Context) { _ = c.conn.RemoveMatchSignalContext(bctx, match...) }))
	if err := o.CallWithContext(ctx, charIf+".StartNotify", 0).Err; err != nil {
		stop()
		return nil, nil, fmt.Errorf("subscribe %s: %w", uuid, err)
	}
	cleanup = append(cleanup, bg(func(bctx context.Context) { _ = o.CallWithContext(bctx, charIf+".StopNotify", 0).Err }))

	out := make(chan []byte, 256)
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer close(out)
		for {
			select {
			case <-done:
				return
			case sig, ok := <-sigs:
				if !ok {
					return
				}
				if v, ok := changedValue(sig, ch); ok {
					select {
					case out <- v:
					case <-done:
						return
					}
				}
			}
		}
	}()
	// The goroutine stops first, so nothing reads sigs once it is removed.
	cleanup = append(cleanup, func() { close(done); <-finished })
	return out, stop, nil
}

// changedValue is the new Value of the characteristic at ch, if s announces one.
func changedValue(s *dbus.Signal, ch dbus.ObjectPath) ([]byte, bool) {
	if s.Path != ch || s.Name != propsChanged || len(s.Body) < 2 {
		return nil, false
	}
	if iface, _ := s.Body[0].(string); iface != charIf {
		return nil, false
	}
	changed, ok := s.Body[1].(map[string]dbus.Variant)
	if !ok {
		return nil, false
	}
	v, ok := changed["Value"].Value().([]byte)
	return v, ok
}

// open connects to the device at mac and lists its services. Call done,
// which disconnects, in every case.
func (c *Client) open(ctx context.Context, mac string) (s *session, done func(), err error) {
	done = func() {}
	objs, err := c.managed(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, done, fmt.Errorf("list bluez objects: %w: %w", ErrUnresponsive, err)
	}
	if err != nil {
		return nil, done, fmt.Errorf("list bluez objects: %w", err)
	}
	adapter, ok := findAdapter(objs)
	if !ok {
		return nil, done, errors.New("no bluetooth adapter (is bluetooth enabled?)")
	}
	dev := devicePath(adapter, mac)
	if _, known := objs[dev]; !known {
		if err := c.discover(ctx, adapter, dev, mac); err != nil {
			return nil, done, err
		}
	}

	d := c.conn.Object(service, dev)
	// Disconnect even when Connect fails: a Connect that timed out here is
	// still pending in BlueZ, and connecting pauses the scan.
	done = func() {
		dctx, cancel := context.WithTimeout(context.Background(), disconnectT)
		defer cancel()
		_ = d.CallWithContext(dctx, deviceIf+".Disconnect", 0).Err
	}
	if err := d.CallWithContext(ctx, deviceIf+".Connect", 0).Err; err != nil {
		return nil, done, fmt.Errorf("connect: %w", err)
	}
	if err := waitTrue(ctx, func() (bool, error) {
		v, err := getProp(ctx, d, deviceIf, "ServicesResolved")
		if err != nil {
			return false, err
		}
		b, _ := v.Value().(bool)
		return b, nil
	}); err != nil {
		return nil, done, fmt.Errorf("resolve services: %w", err)
	}
	objs, err = c.managed(ctx)
	if err != nil {
		return nil, done, fmt.Errorf("list services: %w", err)
	}
	return &session{c: c, dev: dev, objs: objs}, done, nil
}

func getProp(ctx context.Context, o dbus.BusObject, iface, prop string) (dbus.Variant, error) {
	var v dbus.Variant
	err := o.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, iface, prop).Store(&v)
	return v, err
}

// discover scans until BlueZ knows the device at path dev.
func (c *Client) discover(ctx context.Context, adapter, dev dbus.ObjectPath, mac string) error {
	sigs := make(chan *dbus.Signal, 64)
	c.conn.Signal(sigs)
	defer c.conn.RemoveSignal(sigs)

	match := []dbus.MatchOption{
		dbus.WithMatchObjectPath("/"),
		dbus.WithMatchInterface(objManager),
		dbus.WithMatchMember("InterfacesAdded"),
	}
	if err := c.conn.AddMatchSignalContext(ctx, match...); err != nil {
		return fmt.Errorf("watch devices: %w", err)
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), disconnectT)
		defer cancel()
		_ = c.conn.RemoveMatchSignalContext(rctx, match...)
	}()

	a := c.conn.Object(service, adapter)
	setDiscoveryFilter(ctx, a, mac, false)
	if err := a.CallWithContext(ctx, adapterIf+".StartDiscovery", 0).Err; err != nil {
		return fmt.Errorf("start scan: %w", err)
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), disconnectT)
		defer cancel()
		_ = a.CallWithContext(sctx, adapterIf+".StopDiscovery", 0).Err
	}()

	// Check once after subscribing in case the device appeared in the window
	// between GetManagedObjects and AddMatchSignal.
	if _, err := getProp(ctx, c.conn.Object(service, dev), deviceIf, "Address"); err == nil {
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("device not seen while scanning: %w", ctx.Err())
		case s, ok := <-sigs:
			if !ok {
				return errors.New("device not seen while scanning: bus connection closed")
			}
			if isDeviceAdded(s, dev) {
				return nil
			}
		}
	}
}

func setDiscoveryFilter(ctx context.Context, a dbus.BusObject, mac string, duplicateData bool) {
	filter := map[string]dbus.Variant{
		"Transport": dbus.MakeVariant("le"),
		"Pattern":   dbus.MakeVariant(strings.ToUpper(mac)),
	}
	if duplicateData {
		filter["DuplicateData"] = dbus.MakeVariant(true)
	}
	if a.CallWithContext(ctx, adapterIf+".SetDiscoveryFilter", 0, filter).Err != nil {
		delete(filter, "Pattern")
		_ = a.CallWithContext(ctx, adapterIf+".SetDiscoveryFilter", 0, filter).Err
	}
}

func isDeviceAdded(s *dbus.Signal, dev dbus.ObjectPath) bool {
	if s.Name != objManager+".InterfacesAdded" || len(s.Body) < 2 {
		return false
	}
	path, ok := s.Body[0].(dbus.ObjectPath)
	if !ok || path != dev {
		return false
	}
	ifaces, ok := s.Body[1].(map[string]map[string]dbus.Variant)
	if !ok {
		return false
	}
	_, hasDev := ifaces[deviceIf]
	return hasDev
}

// waitTrue calls f until it reports true, fails, or ctx ends.
func waitTrue(ctx context.Context, f func() (bool, error)) error {
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	for {
		ok, err := f()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// findAdapter returns the first adapter (the lowest path, for determinism).
func findAdapter(objs objects) (dbus.ObjectPath, bool) {
	var best dbus.ObjectPath
	for p, ifs := range objs {
		if _, ok := ifs[adapterIf]; ok && (best == "" || p < best) {
			best = p
		}
	}
	return best, best != ""
}

// devicePath is where BlueZ puts the device with this address.
func devicePath(adapter dbus.ObjectPath, mac string) dbus.ObjectPath {
	return dbus.ObjectPath(string(adapter) + "/dev_" + strings.NewReplacer(":", "_", "-", "_").Replace(strings.ToUpper(mac)))
}

// findCharacteristic returns the path of the device's characteristic with the
// given UUID.
func findCharacteristic(objs objects, dev dbus.ObjectPath, uuid string) (dbus.ObjectPath, bool) {
	prefix := string(dev) + "/"
	for p, ifs := range objs {
		props, ok := ifs[charIf]
		if !ok || !strings.HasPrefix(string(p), prefix) {
			continue
		}
		if u, _ := props["UUID"].Value().(string); strings.EqualFold(u, uuid) {
			return p, true
		}
	}
	return "", false
}
