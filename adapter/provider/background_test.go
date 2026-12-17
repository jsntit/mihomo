package provider

import (
	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/adapter/outbound"
	C "github.com/metacubex/mihomo/constant"
	"testing"
)

type backgroundTestProxy struct {
	*outbound.Base
	starts int
	closes int
	events *[]string
}

func (p *backgroundTestProxy) StartBackground() {
	p.starts++
	if p.events != nil {
		*p.events = append(*p.events, "start:"+p.Name())
	}
}

func (p *backgroundTestProxy) Close() error {
	p.closes++
	if p.events != nil {
		*p.events = append(*p.events, "close:"+p.Name())
	}
	return nil
}

func TestBackgroundProxyProviderLifecycle(t *testing.T) {
	p := &backgroundTestProxy{Base: outbound.NewBase(outbound.BaseOption{Name: "background"})}
	proxies := []C.Proxy{adapter.NewProxy(outbound.NewAutoCloseProxyAdapter(p))}
	hc := NewHealthCheck(proxies, "", 5000, 0, true, nil)
	pd, err := NewCompatibleProvider("test", proxies, hc)
	if err != nil {
		t.Fatal(err)
	}
	defer pd.Close()
	if p.starts != 0 {
		t.Fatal("constructing a provider started network activity")
	}
	if err := pd.Initial(); err != nil {
		t.Fatal(err)
	}
	if p.starts != 1 {
		t.Fatalf("background startup lost through adapter wrapper: %d", p.starts)
	}
	pd.setProxies(proxies)
	if p.starts != 2 {
		t.Fatal("updated provider did not start its background proxies")
	}
	if p.closes != 0 {
		t.Fatalf("unchanged proxy was unexpectedly closed: %d", p.closes)
	}
}

func TestBackgroundProxyProviderClosesReplacedBeforeStart(t *testing.T) {
	var events []string
	oldProxy := &backgroundTestProxy{Base: outbound.NewBase(outbound.BaseOption{Name: "old"}), events: &events}
	newProxy := &backgroundTestProxy{Base: outbound.NewBase(outbound.BaseOption{Name: "new"}), events: &events}
	initial := []C.Proxy{adapter.NewProxy(outbound.NewAutoCloseProxyAdapter(oldProxy))}
	updated := []C.Proxy{adapter.NewProxy(outbound.NewAutoCloseProxyAdapter(newProxy))}
	hc := NewHealthCheck(initial, "", 5000, 0, true, nil)
	pd, err := NewCompatibleProvider("test-replace", initial, hc)
	if err != nil {
		t.Fatal(err)
	}
	defer pd.Close()
	if err := pd.Initial(); err != nil {
		t.Fatal(err)
	}
	pd.setProxies(updated)
	if oldProxy.closes != 1 || newProxy.starts != 1 {
		t.Fatalf("old closes=%d new starts=%d, want 1 and 1", oldProxy.closes, newProxy.starts)
	}
	want := []string{"start:old", "close:old", "start:new"}
	if len(events) != len(want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events = %v, want %v", events, want)
		}
	}
}
