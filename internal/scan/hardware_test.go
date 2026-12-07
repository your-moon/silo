package scan

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/your-moon/silo/internal/config"
)

const domainXMLText = `<domain type='kvm'>
  <name>ci-2</name>
  <uuid>5A1B2C3D-0000-4000-8000-ABCDEF012345</uuid>
  <devices>
    <disk type='file' device='disk'><driver name='qemu' type='raw'/><source file='/srv/ci/data/ci-2-disk.qcow2'/><target dev='vda'/></disk>
    <disk type='file' device='cdrom'><source file='/srv/ci/data/install.iso'/></disk>
    <disk type='block' device='disk'><source dev='/dev/vg/lv'/></disk>
    <disk type='file' device='disk'><source file='/srv/ci/data/ci-2-init.qcow2'/></disk>
  </devices>
</domain>`

func TestParseDomainTakesFileDisksOnly(t *testing.T) {
	d, err := ParseDomain([]byte(domainXMLText))
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "ci-2" || d.UUID != "5a1b2c3d-0000-4000-8000-abcdef012345" {
		t.Fatalf("%+v", d)
	}
	if strings.Join(d.Files, ",") != "/srv/ci/data/ci-2-disk.qcow2,/srv/ci/data/ci-2-init.qcow2" {
		t.Fatalf("files %v (cdrom and block disks are not guest disk files)", d.Files)
	}
	if _, err := ParseDomain([]byte("<domain")); err == nil {
		t.Error("broken XML accepted")
	}
}

func qcowHeader(size uint64) []byte {
	h := make([]byte, 72)
	copy(h, "QFI\xfb")
	binary.BigEndian.PutUint32(h[4:], 3)
	binary.BigEndian.PutUint64(h[24:], size)
	return h
}

func TestQcowVirtualSize(t *testing.T) {
	if n, ok := QcowVirtualSize(qcowHeader(101 << 30)); !ok || n != 101<<30 {
		t.Fatalf("%d %v", n, ok)
	}
	if _, ok := QcowVirtualSize([]byte("not a qcow header at all, just text.....")); ok {
		t.Error("a raw file is not qcow2")
	}
	if _, ok := QcowVirtualSize(qcowHeader(1 << 63)); ok {
		t.Error("absurd size accepted")
	}
	if _, ok := QcowVirtualSize([]byte("QFI\xfb")); ok {
		t.Error("short header accepted")
	}
}

func TestStatGuestDiskRawNamedQcow2AndRealQcow2(t *testing.T) {
	dir := t.TempDir()
	raw := filepath.Join(dir, "disk.qcow2") // a RAW file despite the name, like ci-2's
	f, _ := os.Create(raw)
	f.Write([]byte("raw bytes"))
	f.Truncate(8 << 20) // sparse: 8 MiB virtual, a few KiB allocated
	f.Close()
	g, err := StatGuestDisk(raw)
	if err != nil || g.Format != "raw" || g.Virtual != 8<<20 || g.Allocated <= 0 || g.Allocated >= 8<<20 {
		t.Fatalf("%+v %v (virtual must be st_size and allocated st_blocks)", g, err)
	}
	q := filepath.Join(dir, "real.img")
	os.WriteFile(q, qcowHeader(50<<30), 0o644)
	if g, _ := StatGuestDisk(q); g.Format != "qcow2" || g.Virtual != 50<<30 {
		t.Fatalf("qcow2: %+v (virtual from the header, not the file size)", g)
	}
	if _, err := StatGuestDisk(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing file")
	}
}

func withLibvirt(t *testing.T, xmlText, uuidFile string) (disk string) {
	t.Helper()
	dir := t.TempDir()
	disk = filepath.Join(dir, "g.img")
	f, _ := os.Create(disk)
	f.Truncate(4 << 20)
	f.Close()
	lv := filepath.Join(dir, "libvirt")
	os.MkdirAll(lv, 0o755)
	if xmlText != "" {
		os.WriteFile(filepath.Join(lv, "g.xml"), []byte(strings.ReplaceAll(xmlText, "@DISK@", disk)), 0o600)
	}
	oldL, oldU := LibvirtDir, ProductUUIDFile
	LibvirtDir, ProductUUIDFile = lv, filepath.Join(dir, "product_uuid")
	if uuidFile != "" {
		os.WriteFile(ProductUUIDFile, []byte(uuidFile), 0o600)
	}
	t.Cleanup(func() { LibvirtDir, ProductUUIDFile = oldL, oldU })
	return disk
}

const smallXML = `<domain><name>g</name><uuid>AA-11</uuid><devices><disk type='file' device='disk'><source file='@DISK@'/></disk></devices></domain>`

func TestCollectHardwareDiscoversDisksUUIDAndMount(t *testing.T) {
	disk := withLibvirt(t, smallXML, "BB-22\n")
	hw, warns := collectHardware(config.Default(), []Disk{{Mount: "/"}, {Mount: filepath.Dir(disk)}}, nil)
	if hw == nil || len(warns) != 0 || hw.VMUUID != "bb-22" || len(hw.GuestDisks) != 1 {
		t.Fatalf("%+v %v", hw, warns)
	}
	g := hw.GuestDisks[0]
	if g.Path != disk || g.UUID != "aa-11" || g.Domain != "g" || g.Virtual != 4<<20 || g.Mount != filepath.Dir(disk) {
		t.Fatalf("%+v", g)
	}
}

func TestCollectHardwareFallsBackToConfigWhenXMLUnreadableAndVMUUIDFromConfig(t *testing.T) {
	disk := withLibvirt(t, "", "") // no xml, no product_uuid
	cfg := config.Default()
	cfg.Guests = []config.Guest{{Disk: disk, Host: "ci-2"}, {Disk: disk + ".gone", Host: "x"}}
	cfg.VMUUID = "CC-33"
	hw, warns := collectHardware(cfg, nil, nil)
	if hw == nil || hw.VMUUID != "cc-33" || len(hw.GuestDisks) != 1 || hw.GuestDisks[0].UUID != "" {
		t.Fatalf("%+v", hw)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], ".gone") {
		t.Errorf("a configured disk that is missing is one warning, got %v", warns)
	}
}

func TestCollectHardwareNothingToSayIsNil(t *testing.T) {
	withLibvirt(t, "", "")
	if hw, _ := collectHardware(config.Default(), nil, nil); hw != nil {
		t.Fatalf("%+v", hw)
	}
}

func TestProductUUIDReadableBeatsConfig(t *testing.T) {
	withLibvirt(t, "", "dd-44")
	cfg := config.Default()
	cfg.VMUUID = "ee-55"
	if hw, _ := collectHardware(cfg, nil, nil); hw == nil || hw.VMUUID != "dd-44" {
		t.Fatalf("%+v", hw)
	}
}

func TestRunMarksServicesAndRecordsOwnPSI(t *testing.T) {
	host, _ := os.Hostname()
	mirror, athens, other := t.TempDir(), t.TempDir(), t.TempDir()
	no := false
	cfg := &config.Config{Docker: &no,
		Caches: []config.Cache{
			{Name: "mirror", Path: mirror, Owner: "ci-shared", Kind: "proxy"}, // a cache entry already measures this service
			{Name: "other", Path: other, Owner: "team-b"},
		},
		Services: []config.Service{
			{Name: "registry-mirror", Host: host, Path: mirror, Kind: "mirror"},
			{Name: "athens", Host: host, Path: athens, Kind: "proxy"},            // no cache entry: the scan adds a measure-only one
			{Name: "far-away", Host: "someone-else", Path: other, Kind: "proxy"}, // another host measures that service
		}}
	snap, err := Run(context.Background(), Options{Config: cfg, Now: t0,
		Pressure: func() (float64, bool) { return 5, true }, // what walks react to; the snapshot must record OwnPSI instead
		OwnPSI:   func() (float64, bool) { return 37, true },
		Walker: func(_ context.Context, _ string, _ int, _ string, _ time.Time) (DirStat, error) {
			return DirStat{Size: 1 << 30, Newest: t0}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if snap.IOFull == nil || *snap.IOFull != 37 {
		t.Fatalf("io_full %v, want our own 37", snap.IOFull)
	}
	by := map[string]Item{}
	for _, it := range snap.Items {
		by[it.Path] = it
	}
	if it := by[mirror]; it.Service != "registry-mirror" || it.Owner != config.ServiceOwner {
		t.Errorf("mirror: %+v", it)
	}
	if it := by[athens]; it.Service != "athens" || it.Owner != config.ServiceOwner || it.Size != 1<<30 {
		t.Errorf("athens: %+v", it)
	}
	if it := by[other]; it.Service != "" || it.Owner != "team-b" {
		t.Errorf("a service of another host must not mark this host's item: %+v", it)
	}
}
