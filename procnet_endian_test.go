package container

import (
	"context"
	"testing"

	"github.com/hirokazumiyaji/container-go/wait"
)

func TestBigEndianArchitecture(t *testing.T) {
	t.Parallel()
	tests := []struct {
		arch  string
		big   bool
		known bool
	}{
		{"s390x", true, true},
		{"ppc64", true, true},
		{"mips", true, true},
		{"mips64", true, true},
		{"ppc64le", false, true},
		{"mipsle", false, true},
		{"mips64le", false, true},
		{"amd64", false, true},
		{"arm64", false, true},
		{"riscv64", false, true},
		{"", false, false},
		{"mystery", false, false},
	}
	for _, tc := range tests {
		big, known := bigEndianArchitecture(tc.arch)
		if big != tc.big || known != tc.known {
			t.Errorf("bigEndianArchitecture(%q) = %v, %v; want %v, %v", tc.arch, big, known, tc.big, tc.known)
		}
	}
}

func TestProcNetLoopbackAddressBigEndian(t *testing.T) {
	t.Parallel()
	tests := []struct {
		field string
		want  bool
		ok    bool
	}{
		{field: "7F000001:1F90", want: true, ok: true},
		{field: "7F030201:1F90", want: true, ok: true},
		{field: "C0A80101:1F90", want: false, ok: true},
		{field: "00000000:1F90", want: false, ok: true},
		{field: "00000000000000000000000000000001:1F90", want: true, ok: true},
		{field: "00000000000000000000FFFF7F000001:1F90", want: true, ok: true},
		{field: "00000000000000000000FFFFC0A80101:1F90", want: false, ok: true},
		{field: "not-hex!:1F90", want: false, ok: false},
	}
	for _, tc := range tests {
		got, ok := procNetLoopbackAddressEndian([]byte(tc.field), true)
		if ok != tc.ok || got != tc.want {
			t.Errorf("procNetLoopbackAddressEndian(%q, true) = %v, %v; want %v, %v", tc.field, got, ok, tc.want, tc.ok)
		}
	}
}

func TestScanProcNetLineBigEndian(t *testing.T) {
	t.Parallel()
	loopback := []byte("  0: 7F000001:1F90 00000000:0000 0A 00000000:00000000 00000000 00000000 1000 0 12345 1 0000000000000000 100 0 0 10 0")
	listening, loopbackSeen, socketLine, _ := scanProcNetLineEndian(loopback, 8080, true)
	if listening || !loopbackSeen || !socketLine {
		t.Fatalf("big-endian IPv4 loopback row: listening=%v loopback=%v socket=%v, want false,true,true", listening, loopbackSeen, socketLine)
	}
	external := []byte("  0: C0A80101:1F90 00000000:0000 0A 00000000:00000000 00000000 00000000 1000 0 12345 1 0000000000000000 100 0 0 10 0")
	listening, loopbackSeen, socketLine, _ = scanProcNetLineEndian(external, 8080, true)
	if !listening || loopbackSeen || !socketLine {
		t.Fatalf("big-endian IPv4 external row: listening=%v loopback=%v socket=%v, want true,false,true", listening, loopbackSeen, socketLine)
	}
	loopback6 := []byte("   0: 00000000000000000000000000000001:1F90 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 999 0 12345 1 0000000000000000 100 0 0 10 0")
	listening, loopbackSeen, socketLine, _ = scanProcNetLineEndian(loopback6, 8080, true)
	if listening || !loopbackSeen || !socketLine {
		t.Fatalf("big-endian IPv6 loopback row: listening=%v loopback=%v socket=%v, want false,true,true", listening, loopbackSeen, socketLine)
	}
}

type dockerVersionArchRunner struct {
	*execRunner
	versionJSON string
}

func (r *dockerVersionArchRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && args[0] == "version" {
		return []byte(r.versionJSON), nil, nil
	}
	return r.execRunner.Run(ctx, args...)
}

func TestContainerPortStatusUsesRemoteDockerArchitecture(t *testing.T) {
	t.Parallel()
	// 127.0.0.1:6379 LISTEN in big-endian kernel byte order.
	bigEndianLoopback := procNetHeader + "   0: 7F000001:18EB 00000000:0000 0A 00000000:00000000 00000000 00000000 1000 0 12345 1 0000000000000000 100 0 0 10 0\n"
	tests := []struct {
		name string
		arch string
		want wait.PortListenStatus
	}{
		{name: "s390x is big-endian", arch: "s390x", want: wait.PortListenClosed},
		{name: "amd64 is little-endian", arch: "amd64", want: wait.PortListenOpen},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := newDockerTestRunner()
			runner := &dockerVersionArchRunner{
				execRunner:  &execRunner{fakeRunner: base, execStdout: bigEndianLoopback},
				versionJSON: `{"Server":{"Version":"29.7.2","Os":"linux","Arch":"` + tc.arch + `"}}`,
			}
			eng := dockerEngine{resolvedTarget: &dockerTargetEndpoint{
				rawHost: "tcp://docker.example:2375", scheme: "tcp", host: "docker.example",
				isRemote: true, clientHost: "docker.example",
			}}
			ctr := &Container{id: "myctr", runner: runner, eng: eng, sync: &lockPack{uid: dockerFixtureID}}
			status, err := (waitTarget{c: ctr}).ContainerPortStatus(context.Background(), "6379/tcp")
			if err != nil {
				t.Fatalf("ContainerPortStatus: %v", err)
			}
			if status != tc.want {
				t.Fatalf("status = %v, want %v", status, tc.want)
			}
		})
	}
}
