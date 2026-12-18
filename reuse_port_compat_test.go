package container

import (
	"errors"
	"testing"
)

func TestCheckReusePortCompatRemoteLoopbackUnreachable(t *testing.T) {
	t.Parallel()
	cfg := newConfig()
	cfg.name = "shared"
	cfg.eng = dockerEngine{resolvedTarget: &dockerTargetEndpoint{
		rawHost: "tcp://192.0.2.10:2375", host: "192.0.2.10", clientHost: "192.0.2.10", isRemote: true,
	}}
	if err := WithExposedPorts("6379")(cfg); err != nil {
		t.Fatal(err)
	}
	info := &engineInfo{bound: []boundPort{{
		containerPort: 6379, proto: "tcp", hostAddr: "127.0.0.1", hostPort: 32768,
	}}}
	err := checkReusePortCompat(info, cfg)
	if !errors.Is(err, ErrReuseMismatch) || !errors.Is(err, ErrEndpointUnreachable) {
		t.Fatalf("got %v, want reuse mismatch wrapping unreachable endpoint", err)
	}
}

func TestCheckReusePortCompatRemotePrefersNonLoopback(t *testing.T) {
	t.Parallel()
	cfg := newConfig()
	cfg.name = "shared"
	cfg.eng = dockerEngine{resolvedTarget: &dockerTargetEndpoint{
		rawHost: "tcp://192.0.2.10:2375", host: "192.0.2.10", clientHost: "192.0.2.10", isRemote: true,
	}}
	if err := WithExposedPorts("6379")(cfg); err != nil {
		t.Fatal(err)
	}
	info := &engineInfo{bound: []boundPort{
		{containerPort: 6379, proto: "tcp", hostAddr: "127.0.0.1", hostPort: 32768},
		{containerPort: 6379, proto: "tcp", hostAddr: "192.0.2.10", hostPort: 32768},
	}}
	if err := checkReusePortCompat(info, cfg); err != nil {
		t.Fatalf("got %v, want success when a non-loopback binding exists", err)
	}
}

func TestCheckReusePortCompatPublishedHostPortAndIP(t *testing.T) {
	t.Parallel()
	cfg := newConfig()
	cfg.name = "shared"
	cfg.eng = dockerEngine{}
	if err := WithPublishedPort("127.0.0.1:16379:6379/tcp")(cfg); err != nil {
		t.Fatal(err)
	}
	info := &engineInfo{bound: []boundPort{
		{containerPort: 6379, proto: "tcp", hostAddr: "0.0.0.0", hostPort: 32768},
		{containerPort: 6379, proto: "tcp", hostAddr: "127.0.0.1", hostPort: 16379},
	}}
	if err := checkReusePortCompat(info, cfg); err != nil {
		t.Fatalf("got %v, want explicit publish match", err)
	}

	info.bound = []boundPort{
		{containerPort: 6379, proto: "tcp", hostAddr: "0.0.0.0", hostPort: 32768},
		{containerPort: 6379, proto: "tcp", hostAddr: "10.0.0.1", hostPort: 16379},
	}
	err := checkReusePortCompat(info, cfg)
	if !errors.Is(err, ErrReuseMismatch) || !errors.Is(err, errReusePortPending) {
		t.Fatalf("got %v, want pending mismatch when host IP does not match", err)
	}
}

func TestCheckReusePortCompatDirectIPSkipsExposed(t *testing.T) {
	t.Parallel()
	cfg := newConfig()
	cfg.name = "shared"
	cfg.eng = appleEngine{}
	if err := WithExposedPorts("6379")(cfg); err != nil {
		t.Fatal(err)
	}
	if err := WithPublishedPort("127.0.0.1:16379:6379/tcp")(cfg); err != nil {
		t.Fatal(err)
	}
	info := &engineInfo{bound: []boundPort{{
		containerPort: 6379, proto: "tcp", hostAddr: "127.0.0.1", hostPort: 16379,
	}}}
	if err := checkReusePortCompat(info, cfg); err != nil {
		t.Fatalf("got %v, want success for explicit publish on direct-IP", err)
	}
}
