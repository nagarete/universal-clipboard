package iphone

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"time"

	"github.com/narasaka/universal-clipboard/internal/nearby"
	"github.com/narasaka/universal-clipboard/internal/phone"
)

const visitTimeout = 40 * time.Second

func RunOnDemand(ctx context.Context, id string, wifi bool, port, limit int) error {
	stayConnected := func(ctx context.Context) error { return Run(ctx, id, wifi, port, limit) }
	if !wifi {
		return stayConnected(ctx)
	}
	err := runOnDemand(ctx, id, port, limit)
	switch {
	case errors.Is(err, nearby.ErrUnavailable):
		log.Printf("iphone: %v, staying connected instead", err)
		return nearby.UntilAvailable(ctx, stayConnected)
	case errors.Is(err, phone.ErrWired):
		return stayConnected(ctx)
	}
	return err
}

func runOnDemand(ctx context.Context, id string, port, limit int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	adverts, err := nearby.Listen(ctx, appleCompany)
	if err != nil {
		return err
	}
	v := &visitor{
		id:     id,
		limit:  limit,
		client: phone.Client{URL: fmt.Sprintf("http://127.0.0.1:%d/v1/ios", port), Origin: origin},
	}
	copies, err := v.client.Subscribe(ctx, limit)
	if err != nil {
		return err
	}
	signals := make(chan struct{}, 1)
	v.filter = newSignalFilter(func() {
		select {
		case signals <- struct{}{}:
		default:
		}
	})
	rings := make(chan struct{})
	go func() {
		defer close(rings)
		var ready chan<- struct{}
		for {
			select {
			case advert, ok := <-adverts:
				if !ok {
					return
				}
				v.filter.hear(advert.Address, advert.Data)
			case <-signals:
				ready = rings
			case ready <- struct{}{}:
				ready = nil
			}
		}
	}()
	return phone.OnDemand{
		Name:   "iphone",
		Copies: copies,
		Rings:  rings,
		Wired: func(ctx context.Context) bool {
			device, _ := usbPhone(usbDevices(ctx), id)
			return device.Properties.SerialNumber != ""
		},
		Visit: v.visit,
	}.Run(ctx)
}

type visitor struct {
	id     string
	host   string
	limit  int
	client phone.Client
	filter *signalFilter
	seen   revision
}

func (v *visitor) visit(ctx context.Context, job phone.Job) error {
	ctx, cancel := context.WithTimeout(ctx, visitTimeout)
	defer cancel()
	proxy, err := v.dial(ctx)
	if err != nil {
		return err
	}
	defer proxy.Close()
	tun, err := openTunnel(ctx, proxy)
	if err != nil {
		return errors.New("could not open the CoreDevice tunnel")
	}
	ports, err := tun.services(ctx, v.id)
	if err != nil {
		return errors.New("could not verify services on the paired iPhone")
	}
	if ports.board == 0 {
		if ports.image == 0 {
			return errors.New("iPhone image service unavailable. Check Developer Mode")
		}
		if err := tun.mountImage(ctx, ports); err != nil {
			return err
		}
		return errors.New("mounted the Developer Disk Image, reconnecting")
	}
	conn, err := tun.dial(ctx, ports.board)
	if err != nil {
		return errors.New("could not connect to the iPhone pasteboard")
	}
	defer conn.Close()
	client, err := connectXPC(conn, 3)
	if err != nil {
		return errors.New("could not start the pasteboard service")
	}
	return v.sync(ctx, boardClient(conn, client), job)
}

func (v *visitor) sync(ctx context.Context, request requestFunc, job phone.Job) error {
	if job.Text != "" {
		if job.Late && v.seen != (revision{}) {
			info, err := request(pull("allPromised"))
			if err != nil {
				return errors.New("could not read the iPhone pasteboard revision")
			}
			if info.revision != v.seen {
				log.Print("iphone: dropped the waiting copy, the iPhone clipboard changed while it was unreachable")
				_, err := v.fetch(ctx, request)
				return err
			}
		}
		result, err := request(setText(job.Text))
		if err != nil {
			return errors.New("could not write the iPhone pasteboard")
		}
		v.seen = result.revision
		if job.Late {
			log.Print("iphone: synced the waiting copy")
		}
		return nil
	}
	if !job.Fetch {
		info, err := request(pull("allPromised"))
		if err != nil {
			return errors.New("could not read the iPhone pasteboard revision")
		}
		v.seen = info.revision
		return nil
	}
	found, err := v.fetch(ctx, request)
	if err != nil {
		return err
	}
	v.filter.result(found)
	return nil
}

func (v *visitor) fetch(ctx context.Context, request requestFunc) (bool, error) {
	latest, text, err := newText(request, v.seen)
	if err != nil {
		return false, err
	}
	if err := pushText(ctx, v.client, text, v.limit); err != nil {
		return false, err
	}
	found := latest != v.seen
	v.seen = latest
	return found, nil
}

func (v *visitor) dial(ctx context.Context) (net.Conn, error) {
	if v.host != "" {
		if record, err := pairRecord(ctx, v.id); err == nil {
			attempt, cancel := context.WithTimeout(ctx, 2*time.Second)
			conn, err := wirelessProxy(attempt, v.host, v.id, record)
			cancel()
			if err == nil {
				return conn, nil
			}
		}
	}
	conn, host, err := discover(ctx, v.id)
	if err != nil {
		return nil, err
	}
	v.host = host
	return conn, nil
}
