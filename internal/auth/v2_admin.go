package auth

import (
	"encoding/binary"
	"encoding/hex"
	"strings"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/storage"
)

func (s *v2Store) admin(name string) (codec.AdminUser, bool, error) {
	v, err := s.view()
	if err != nil {
		return codec.AdminUser{}, false, err
	}
	defer v.Close()
	row, ok, err := v.GetAdminUser(name)
	if ok && row.Username != name {
		return codec.AdminUser{}, false, codec.ErrMalformedPayload
	}
	return row, ok, err
}

func (s *v2Store) listAdmins() ([]AdminUser, error) {
	v, err := s.view()
	if err != nil {
		return nil, err
	}
	defer v.Close()
	rows, err := v.ListAdminUsers()
	if err != nil {
		return nil, err
	}
	var admins []AdminUser
	for _, row := range rows {
		if validAdminName(row.Username) {
			admins = append(admins, adminFromRow(row))
		}
	}
	return admins, nil
}

const revocationPrefix = "\x00logout:"

func revokedSessionName(hash [16]byte) string {
	return revocationPrefix + hex.EncodeToString(hash[:])
}

func (s *v2Store) revokeSession(hash [16]byte, now time.Time, expiry int64) error {
	_, expired := s.revocations(now.Unix())
	for _, name := range expired {
		if err := s.submitGlobal(storage.PrepareDeleteAdminUser(name)); err != nil {
			return err
		}
	}
	row := codec.AdminUser{
		Username: revokedSessionName(hash), Role: "logout", CreatedAt: now,
		PassHash: binary.BigEndian.AppendUint64(nil, uint64(expiry)),
	}
	return s.submitGlobal(storage.PreparePutAdminUser(row))
}

func revocationState(row codec.AdminUser, now int64) adminRevocationState {
	if row.Role != "logout" || len(row.PassHash) != 8 {
		return adminSessionRevocationUnavailable
	}
	if now >= int64(binary.BigEndian.Uint64(row.PassHash)) {
		return adminSessionActive
	}
	return adminSessionLoggedOut
}

func (s *v2Store) sessionState(hash [16]byte, now int64) adminRevocationState {
	row, ok, err := s.admin(revokedSessionName(hash))
	if err != nil {
		return adminSessionRevocationUnavailable
	}
	if !ok {
		return adminSessionActive
	}
	return revocationState(row, now)
}

func (s *v2Store) revocations(now int64) (count int, expired []string) {
	v, err := s.view()
	if err != nil {
		return 0, nil
	}
	rows, err := v.ListAdminUsers()
	v.Close()
	if err != nil {
		return 0, nil
	}
	for _, row := range rows {
		if !strings.HasPrefix(row.Username, revocationPrefix) {
			continue
		}
		if revocationState(row, now) == adminSessionActive {
			expired = append(expired, row.Username)
		} else {
			count++
		}
	}
	return count, expired
}
