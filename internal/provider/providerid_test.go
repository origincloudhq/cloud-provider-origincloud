package provider

import "testing"

func TestParseProviderID(t *testing.T) {
	n, err := ParseProviderID("origincloud://projects/my-project/zones/eu-central1-az1/instances/i-3xKz9QpRt2")
	if err != nil {
		t.Fatal(err)
	}
	want := InstanceName{Project: "my-project", Zone: "eu-central1-az1", Instance: "i-3xKz9QpRt2"}
	if n != want {
		t.Fatalf("got %+v, want %+v", n, want)
	}
	if got := n.ProviderID(); got != "origincloud://projects/my-project/zones/eu-central1-az1/instances/i-3xKz9QpRt2" {
		t.Fatalf("round trip: %s", got)
	}
}

func TestParseProviderIDRefusesEveryOtherForm(t *testing.T) {
	for _, id := range []string{
		"",
		"i-3xKz9QpRt2",
		"projects/p/zones/eu-central1-az1/instances/i-1",
		"origincloud://i-1",
		"origincloud:///projects/p/zones/eu-central1-az1/instances/i-1",
		"origincloud://projects/p/zones/eu-central1-az1/instances/i-1/",
		"origincloud://projects/p/zones/eu-central1-az1/instances/",
		"origincloud://projects/p/zones/eu-central1-az1/instances/-",
		"origincloud://projects/p/zones/-/instances/i-1",
		"origincloud://projects//zones/eu-central1-az1/instances/i-1",
		"origincloud://projects/p/zones/eu-central1-az1/volumes/i-1",
		"origincloud://projects/p/regions/eu-central1/instances/i-1",
		"origincloud://projects/p/zones/eu-central1-az1/instances/i-1/healthChecks/h",
		"origincloud://zones/eu-central1-az1/instances/i-1",
		"origincloud:////compute.origincloudapis.eu/projects/p/zones/eu-central1-az1/instances/i-1",
		"origincloud://projects/p/zones/eu-central1-az1/instances/i 1",
		"origincloud://projects/p/zones/eu-central1-az1/instances/i-1?x=1",
		"aws:///eu-central-1a/i-0123456789abcdef0",
		"OriginCloud://projects/p/zones/eu-central1-az1/instances/i-1",
	} {
		if n, err := ParseProviderID(id); err == nil {
			t.Errorf("ParseProviderID(%q) = %+v, want an error", id, n)
		}
	}
}

func TestProjectOfFullName(t *testing.T) {
	got, err := ProjectOfFullName("//compute.origincloudapis.eu/projects/my-project/zones/eu-central1-az1/instances/i-1")
	if err != nil || got != "my-project" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, name := range []string{
		"",
		"projects/my-project/zones/eu-central1-az1/instances/i-1",
		"//pvs.origincloudapis.eu/projects/my-project/zones/eu-central1-az1/volumes/v-1",
		"//compute.origincloudapis.eu/projects/my-project/zones/eu-central1-az1",
	} {
		if got, err := ProjectOfFullName(name); err == nil {
			t.Errorf("ProjectOfFullName(%q) = %q, want an error", name, got)
		}
	}
}

func TestAddressInNodeName(t *testing.T) {
	for name, want := range map[string]string{
		"ip-10-0-1-23.internal":  "10.0.1.23",
		"ip-10-0-1-23":           "10.0.1.23",
		"ip-192-168-0-1.example": "192.168.0.1",
	} {
		got, ok := addressInNodeName(name)
		if !ok || got.String() != want {
			t.Errorf("addressInNodeName(%q) = %v, %v; want %s", name, got, ok, want)
		}
	}
	for _, name := range []string{"node-1", "ip-10-0-1.internal", "ip-10-0-1-256.internal", "ip-10-0-01-2", "xip-10-0-1-2", "ip-10-0-1-2-3"} {
		if got, ok := addressInNodeName(name); ok {
			t.Errorf("addressInNodeName(%q) = %v, want none", name, got)
		}
	}
}
