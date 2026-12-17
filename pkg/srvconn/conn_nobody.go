package srvconn

import (
	"errors"
	"os"
	"os/user"
	"slices"
	"strconv"
	"syscall"
)

func usqlCredential() (*syscall.Credential, error) {
	nobody, err := user.Lookup("nobody")
	if err != nil {
		return nil, err
	}
	uid, err := nobodyID(nobody.Uid)
	if err != nil {
		return nil, err
	}
	gid, err := nobodyID(nobody.Gid)
	if err != nil {
		return nil, err
	}
	if os.Getuid() == os.Geteuid() && uint32(os.Geteuid()) == uid && os.Getgid() == os.Getegid() && uint32(os.Getegid()) == gid {
		groups, err := os.Getgroups()
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(groups, func(group int) bool { return uint32(group) != gid }) {
			return nil, nil // Already nobody, no privileged setgroups call needed.
		}
	}
	return &syscall.Credential{Uid: uid, Gid: gid}, nil
}

func nobodyID(s string) (uint32, error) {
	// Darwin can report nobody as -2 instead of the unsigned uid_t.
	if s == "-2" {
		return ^uint32(1), nil
	}
	id, err := strconv.ParseUint(s, 10, 32)
	if err != nil || id == 0 || uint32(id) == ^uint32(0) {
		return 0, errors.New("invalid nobody uid or gid")
	}
	return uint32(id), nil
}
