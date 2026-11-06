package drop

import "strings"

type Namespace struct {
	zone      string
	additions map[string]bool
}

type HostClass string

const (
	Outside        HostClass = "outside"
	DropHost       HostClass = "drop"
	ReservedHost   HostClass = "reserved"
	ManagementHost HostClass = "management"
)

// NewNamespace accepts a canonical ASCII zone and copies operator additions.
func NewNamespace(zone string, reservedLabels []string) (Namespace, error) {
	if !validZone(zone) || len("brine.")+len(zone) > 253 {
		return Namespace{}, ErrName
	}
	n := Namespace{zone: zone, additions: make(map[string]bool, len(reservedLabels))}
	for _, raw := range reservedLabels {
		if !validName(raw) {
			return Namespace{}, ErrName
		}
		n.additions[raw] = true
	}
	return n, nil
}

func validZone(zone string) bool {
	if len(zone) > 253 || !strings.Contains(zone, ".") {
		return false
	}
	numeric := true
	for _, label := range strings.Split(zone, ".") {
		if !validName(label) {
			return false
		}
		numeric = numeric && strings.Trim(label, "0123456789") == ""
	}
	return !numeric
}

func (n Namespace) Zone() string { return n.zone }

func (n Namespace) reserved(raw string) bool {
	switch raw {
	case "www", "api", "admin", "mail", "brine":
		return true
	default:
		return n.additions[raw]
	}
}

// Classify normalizes case and a single DNS root dot so aliases cannot evade a
// namespace exclusion. Ports, IP literals, the apex and deeper names are outside.
// Reserved and management hosts are inside the namespace but never drop names.
func (n Namespace) Classify(host string) (HostClass, Name) {
	if n.zone == "" || len(host) > 254 {
		return Outside, ""
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if len(host) > 253 {
		return Outside, ""
	}
	suffix := "." + n.zone
	if !strings.HasSuffix(host, suffix) {
		return Outside, ""
	}
	label := strings.TrimSuffix(host, suffix)
	if !validName(label) {
		return Outside, ""
	}
	if label == "brine" {
		return ManagementHost, ""
	}
	if n.reserved(label) {
		return ReservedHost, ""
	}
	return DropHost, Name(label)
}
