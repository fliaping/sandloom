package egress

import (
	"testing"
)

func TestEgressPolicyBlocking(t *testing.T) {
	pol, err := NewPolicy([]string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}, nil, false)
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}

	blocked := []string{
		"127.0.0.1",
		"::1",
		"10.0.0.1",
		"172.16.5.1",
		"192.168.1.1",
		"169.254.169.254",
		"100.100.100.200",
		"fd00:ec2::254",
		"::ffff:169.254.169.254",
		"::ffff:127.0.0.1",
		"2002:7f00:0001::1", // 6to4 loopback
		"64:ff9b::10.0.0.1", // NAT64 private
		"fe80::1",           // link-local
	}
	for _, ip := range blocked {
		if v := pol.Check(ip); v == nil {
			t.Errorf("expected %s to be blocked", ip)
		}
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"2606:4700:4700::1111",
	}
	for _, ip := range allowed {
		if v := pol.Check(ip); v != nil {
			t.Errorf("expected %s to be allowed, got: %+v", ip, v)
		}
	}
}

func TestEgressAllowedAndCIDR(t *testing.T) {
	pol, err := NewPolicy([]string{"198.51.100.0/24"}, []string{"10.1.2.3"}, false)
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	if v := pol.Check("10.1.2.3"); v != nil {
		t.Fatalf("expected explicitly allowed literal to pass: %+v", v)
	}
	if v := pol.Check("169.254.169.254"); v == nil {
		t.Fatalf("metadata IP must be blocked")
	}
	if v := pol.Check("198.51.100.42"); v == nil {
		t.Fatalf("explicitly blocked CIDR must be rejected")
	}
}
