package main

import (
	"reflect"
	"testing"

	"github.com/spf13/cobra"
)

func TestTCPPassthroughFlag(t *testing.T) {
	for _, c := range []struct {
		args []string
		want map[string]interface{}
	}{
		{[]string{"--tcp-domain", "dev", "--tcp-port", "9443"},
			map[string]interface{}{"tcp_domain_prefix": "dev", "tcp_host_port": 9443}},
		{[]string{"--tcp-domain", "dev", "--tcp-port", "9443", "--tcp-passthrough"},
			map[string]interface{}{"tcp_domain_prefix": "dev", "tcp_host_port": 9443, "tcp_tls_passthrough": true}},
		{[]string{"--tcp-passthrough=false"},
			map[string]interface{}{"tcp_tls_passthrough": false}},
		{[]string{"--clear-tcp-route"},
			map[string]interface{}{"tcp_domain_prefix": nil, "tcp_host_port": nil, "tcp_tls_passthrough": false}},
	} {
		cmd := &cobra.Command{Use: "x"}
		addProjectFlags(cmd)
		if err := cmd.Flags().Parse(c.args); err != nil {
			t.Fatal(err)
		}
		if got := collectProjectFlags(cmd); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: body = %v, want %v", c.args, got, c.want)
		}
	}
}

func TestTCPRouteSummary(t *testing.T) {
	p := map[string]interface{}{}
	if got := tcpRouteSummary(p); got != "" {
		t.Errorf("no route = %q", got)
	}
	p["tcp_domain_prefix"], p["tcp_host_port"] = "dev", float64(9443)
	if got := tcpRouteSummary(p); got != "dev -> host port 9443 (TLS terminated by Traefik)" {
		t.Errorf("terminating = %q", got)
	}
	p["tcp_tls_passthrough"] = true
	if got := tcpRouteSummary(p); got != "dev -> host port 9443 (TLS passthrough)" {
		t.Errorf("passthrough = %q", got)
	}
}
