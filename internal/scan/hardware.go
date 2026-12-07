package scan

import (
	"encoding/binary"
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/your-moon/silo/internal/config"
)

// LibvirtDir holds the domain XML files of the host's libvirt guests (tests point it elsewhere).
var LibvirtDir = "/etc/libvirt/qemu"

// ProductUUIDFile is where a guest reads its libvirt domain UUID (root-only on most systems).
var ProductUUIDFile = "/sys/class/dmi/id/product_uuid"

// GuestDisk is one libvirt guest disk file this host can see.
type GuestDisk struct {
	Path      string `json:"path"`
	Format    string `json:"format"`    // raw | qcow2, by the file's magic, not its name
	Virtual   int64  `json:"virtual"`   // what the guest sees: st_size of a raw file, the header's size for qcow2
	Allocated int64  `json:"allocated"` // what the file really holds (st_blocks * 512)
	UUID      string `json:"uuid,omitempty"`
	Domain    string `json:"domain,omitempty"`
	Mount     string `json:"mount,omitempty"` // the host disk the file lives on
}

// Hardware is what the scan knows about the machine it runs on beyond its filesystems.
type Hardware struct {
	VMUUID     string      `json:"vm_uuid,omitempty"` // this machine's own libvirt UUID when it is a guest
	GuestDisks []GuestDisk `json:"guest_disks,omitempty"`
}

// Domain is the part of a libvirt domain XML silo reads.
type Domain struct {
	Name  string
	UUID  string
	Files []string // source files of its disks (device="disk", type="file")
}

type domainXML struct {
	Name    string `xml:"name"`
	UUID    string `xml:"uuid"`
	Devices struct {
		Disks []struct {
			Type   string `xml:"type,attr"`
			Device string `xml:"device,attr"`
			Source struct {
				File string `xml:"file,attr"`
			} `xml:"source"`
		} `xml:"disk"`
	} `xml:"devices"`
}

// ParseDomain reads one libvirt domain XML.
func ParseDomain(b []byte) (Domain, error) {
	var x domainXML
	if err := xml.Unmarshal(b, &x); err != nil {
		return Domain{}, err
	}
	d := Domain{Name: strings.TrimSpace(x.Name), UUID: NormUUID(x.UUID)}
	for _, dk := range x.Devices.Disks {
		if dk.Type == "file" && (dk.Device == "" || dk.Device == "disk") && dk.Source.File != "" {
			d.Files = append(d.Files, dk.Source.File)
		}
	}
	return d, nil
}

// NormUUID lower-cases and trims a UUID so two spellings compare equal.
func NormUUID(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// QcowVirtualSize reads the virtual size from a qcow2 header (magic "QFI\xfb", size at byte 24, big endian).
func QcowVirtualSize(header []byte) (int64, bool) {
	if len(header) < 32 || string(header[:4]) != "QFI\xfb" {
		return 0, false
	}
	n := binary.BigEndian.Uint64(header[24:32])
	if n > 1<<62 {
		return 0, false
	}
	return int64(n), true
}

// StatGuestDisk measures one guest disk file. A file the scan user cannot read the header of is taken as raw.
func StatGuestDisk(path string) (GuestDisk, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return GuestDisk{}, err
	}
	g := GuestDisk{Path: path, Format: "raw", Virtual: fi.Size()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		g.Allocated = int64(st.Blocks) * 512
	}
	if f, err := os.Open(path); err == nil {
		hdr := make([]byte, 32)
		n, _ := io.ReadFull(f, hdr)
		f.Close()
		if v, ok := QcowVirtualSize(hdr[:n]); ok {
			g.Format, g.Virtual = "qcow2", v
		}
	}
	return g, nil
}

// collectHardware records the guest disks the scan can see (libvirt XML first, then the config's guests:)
// and this machine's own VM UUID. Nothing here fails a scan: problems become warnings.
func collectHardware(cfg *config.Config, disks []Disk, warns []string) (*Hardware, []string) {
	hw := &Hardware{}
	if b, err := os.ReadFile(ProductUUIDFile); err == nil {
		hw.VMUUID = NormUUID(string(b))
	}
	if hw.VMUUID == "" {
		hw.VMUUID = NormUUID(cfg.VMUUID)
	}
	type src struct{ uuid, domain string }
	paths := map[string]src{}
	if files, err := filepath.Glob(filepath.Join(LibvirtDir, "*.xml")); err == nil {
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				warns = append(warns, "libvirt "+f+": "+err.Error()+" (set guests: in the config)")
				continue
			}
			d, err := ParseDomain(b)
			if err != nil {
				warns = append(warns, "libvirt "+f+": "+err.Error())
				continue
			}
			for _, p := range d.Files {
				paths[p] = src{d.UUID, d.Name}
			}
		}
	}
	for _, g := range cfg.Guests {
		if _, ok := paths[g.Disk]; !ok {
			paths[g.Disk] = src{}
		}
	}
	var names []string
	for p := range paths {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		g, err := StatGuestDisk(p)
		if err != nil {
			warns = append(warns, "guest disk "+p+": "+err.Error())
			continue
		}
		g.UUID, g.Domain, g.Mount = paths[p].uuid, paths[p].domain, MountFor(disks, p)
		hw.GuestDisks = append(hw.GuestDisks, g)
	}
	if hw.VMUUID == "" && len(hw.GuestDisks) == 0 {
		return nil, warns
	}
	return hw, warns
}
