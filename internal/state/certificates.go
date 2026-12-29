package state

import (
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	jet "github.com/go-jet/jet/v2/sqlite"
	"github.com/voidstarit/kouja/internal/state/gen/model"
	"github.com/voidstarit/kouja/internal/state/gen/table"
)

func (tx *sqlTx) PutCertificate(certificate Certificate) error {
	if certificate.SerialNumber == "" || certificate.Role == "" || certificate.Name == "" ||
		certificate.IssuedBy == "" || certificate.CertificatePEM == "" ||
		certificate.ClientCAPEM == "" || certificate.NotBefore.IsZero() ||
		certificate.NotAfter.IsZero() || certificate.CreatedAt.IsZero() {
		return fmt.Errorf("%w: certificate serial, role, name, issuer, PEMs, and times are required", ErrInvalid)
	}
	record := certificateToModel(certificate)
	stmt := table.Certificates.INSERT(table.Certificates.AllColumns).MODEL(&record)
	_, err := stmt.ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) GetCertificate(serial string) (Certificate, error) {
	if serial == "" {
		return Certificate{}, fmt.Errorf("%w: serial number is required", ErrInvalid)
	}
	var record model.Certificates
	err := jet.SELECT(table.Certificates.AllColumns).
		FROM(table.Certificates).
		WHERE(
			table.Certificates.SerialNumber.EQ(jet.String(serial)).
				AND(table.Certificates.NotAfter.GT(jet.String(timeText(nowUTC())))),
		).
		QueryContext(tx.ctx, tx.tx, &record)
	if err != nil {
		return Certificate{}, mapError(err)
	}
	return certificateFromModel(record)
}

func (tx *sqlTx) ListCertificates(pageSize int32, pageToken string) ([]Certificate, string, error) {
	limit := normalizeCertificatePageSize(pageSize)
	now := timeText(nowUTC())
	stmt := jet.SELECT(table.Certificates.AllColumns).
		FROM(table.Certificates).
		WHERE(table.Certificates.NotAfter.GT(jet.String(now)))
	if pageToken != "" {
		createdAt, serial, err := decodeCertificateToken(pageToken)
		if err != nil {
			return nil, "", err
		}
		stmt = stmt.WHERE(
			table.Certificates.NotAfter.GT(jet.String(now)).
				AND(
					table.Certificates.CreatedAt.LT(jet.String(createdAt)).
						OR(
							table.Certificates.CreatedAt.EQ(jet.String(createdAt)).
								AND(table.Certificates.SerialNumber.GT(jet.String(serial))),
						),
				),
		)
	}
	stmt = stmt.
		ORDER_BY(table.Certificates.CreatedAt.DESC(), table.Certificates.SerialNumber.ASC()).
		LIMIT(int64(limit + 1))
	var records []model.Certificates
	if err := stmt.QueryContext(tx.ctx, tx.tx, &records); err != nil {
		return nil, "", mapError(err)
	}
	certificates := make([]Certificate, 0, len(records))
	for _, record := range records {
		certificate, err := certificateFromModel(record)
		if err != nil {
			return nil, "", err
		}
		certificates = append(certificates, certificate)
	}
	next := ""
	if len(certificates) > limit {
		certificates = certificates[:limit]
		last := certificates[len(certificates)-1]
		next = encodeCertificateToken(last.CreatedAt, last.SerialNumber)
	}
	return certificates, next, nil
}

func normalizeCertificatePageSize(pageSize int32) int {
	if pageSize <= 0 {
		return 50
	}
	if pageSize > 100 {
		return 100
	}
	return int(pageSize)
}

func encodeCertificateToken(createdAt time.Time, serial string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(timeText(createdAt) + "|" + serial))
}

func decodeCertificateToken(token string) (string, string, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", "", fmt.Errorf("%w: invalid page token", ErrInvalid)
	}
	parts := strings.SplitN(string(decoded), "|", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("%w: invalid page token", ErrInvalid)
	}
	if _, err := timeFromText(parts[0]); err != nil {
		return "", "", err
	}
	return parts[0], parts[1], nil
}

func (tx *sqlTx) RevokeCertificate(serial, reason string, at time.Time) (Certificate, error) {
	if serial == "" {
		return Certificate{}, fmt.Errorf("%w: serial number is required", ErrInvalid)
	}
	if at.IsZero() {
		at = nowUTC()
	}
	result, err := table.Certificates.
		UPDATE(table.Certificates.RevokedAt, table.Certificates.RevokedReason).
		SET(timeText(at), nullableStringValue(reason)).
		WHERE(
			table.Certificates.SerialNumber.EQ(jet.String(serial)).
				AND(table.Certificates.RevokedAt.IS_NULL()),
		).
		ExecContext(tx.ctx, tx.tx)
	if err != nil {
		return Certificate{}, mapError(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return Certificate{}, mapError(err)
	}
	certificate, err := tx.GetCertificate(serial)
	if err != nil {
		return Certificate{}, err
	}
	if affected == 0 && certificate.RevokedAt == nil {
		return Certificate{}, ErrNotFound
	}
	return certificate, nil
}

func (tx *sqlTx) DeleteCertificate(serial string) error {
	if serial == "" {
		return fmt.Errorf("%w: serial number is required", ErrInvalid)
	}
	_, err := table.Certificates.DELETE().
		WHERE(table.Certificates.SerialNumber.EQ(jet.String(serial))).
		ExecContext(tx.ctx, tx.tx)
	return mapError(err)
}

func (tx *sqlTx) ListExpiredCertificates(before time.Time) ([]Certificate, error) {
	var records []model.Certificates
	err := jet.SELECT(table.Certificates.AllColumns).
		FROM(table.Certificates).
		WHERE(table.Certificates.NotAfter.LT_EQ(jet.String(timeText(before)))).
		ORDER_BY(table.Certificates.NotAfter.ASC()).
		QueryContext(tx.ctx, tx.tx, &records)
	if err != nil {
		return nil, mapError(err)
	}
	certificates := make([]Certificate, 0, len(records))
	for _, record := range records {
		certificate, err := certificateFromModel(record)
		if err != nil {
			return nil, err
		}
		certificates = append(certificates, certificate)
	}
	return certificates, nil
}

func (tx *sqlTx) ListRevokedSerials() ([]string, error) {
	var records []model.Certificates
	err := jet.SELECT(table.Certificates.AllColumns).
		FROM(table.Certificates).
		WHERE(
			table.Certificates.RevokedAt.IS_NOT_NULL().
				AND(table.Certificates.NotAfter.GT(jet.String(timeText(nowUTC())))),
		).
		ORDER_BY(table.Certificates.SerialNumber.ASC()).
		QueryContext(tx.ctx, tx.tx, &records)
	if err != nil {
		return nil, mapError(err)
	}
	serials := make([]string, 0, len(records))
	for _, record := range records {
		serials = append(serials, stringValue(record.SerialNumber))
	}
	return serials, nil
}

func (tx *sqlTx) CountActiveCertificates(now time.Time) (int, error) {
	var result struct {
		Count int64
	}
	err := jet.SELECT(jet.COUNT(table.Certificates.SerialNumber).AS("count")).
		FROM(table.Certificates).
		WHERE(
			table.Certificates.RevokedAt.IS_NULL().
				AND(table.Certificates.NotAfter.GT(jet.String(timeText(now)))),
		).
		QueryContext(tx.ctx, tx.tx, &result)
	if err != nil {
		return 0, mapError(err)
	}
	return int(result.Count), nil
}
