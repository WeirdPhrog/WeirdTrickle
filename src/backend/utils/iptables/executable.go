package iptables

type Executable interface {
	Save() ([]byte, error)
	Restore([]byte) error
	Proto() Protocol
	// Tables lists the tables the kernel knows. fs.ErrNotExist means that it
	// has no iptables support for the family at all.
	Tables() ([]string, error)
}
