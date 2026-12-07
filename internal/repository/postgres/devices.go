package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/secret"
)

// Devices implements domain.DeviceRepository on the devices table; the keys
// are sealed with box (WithSecrets), stored as they are without it (tests).
type Devices struct {
	pool *pgxpool.Pool
	box  *secret.Box
}

// deviceKeyName is the name the device keys are sealed under.
const deviceKeyName = "device_key"

const (
	deviceColumns = `id, home_id, device_id, key, manifest, manifest_at, state, state_at, online, status_at,
       helpers, COALESCE(created_by, 0), created_at, kind, config`

	sqlDeviceCreate = `
INSERT INTO devices (home_id, device_id, key, created_by, kind, config) VALUES ($1, $2, $3, NULLIF($4, 0), $5, $6)
RETURNING id, created_at`
	sqlDeviceList     = `SELECT ` + deviceColumns + ` FROM devices ORDER BY home_id, id`
	sqlDeviceKey      = `UPDATE devices SET key = $2 WHERE id = $1`
	sqlDeviceManifest = `UPDATE devices SET manifest = $2, manifest_at = $3 WHERE id = $1`
	sqlDeviceState    = `UPDATE devices SET state = $2, state_at = $3 WHERE id = $1`
	sqlDeviceOnline   = `UPDATE devices SET online = $2, status_at = $3 WHERE id = $1`
	sqlDeviceHelpers  = `UPDATE devices SET helpers = $2 WHERE id = $1`
	sqlDeviceConfig   = `UPDATE devices SET config = $2 WHERE id = $1`
	sqlDeviceDelete   = `DELETE FROM devices WHERE home_id = $1 AND id = $2`
)

func (r *Devices) seal(key string) (string, error) {
	if r.box == nil {
		return key, nil
	}
	return r.box.Seal(deviceKeyName, key)
}

func (r *Devices) unseal(v string) (string, error) {
	if r.box == nil {
		return v, nil
	}
	return r.box.Unseal(deviceKeyName, v)
}

// Create implements domain.DeviceRepository.
func (r *Devices) Create(ctx context.Context, d *domain.Device) error {
	key, err := r.seal(d.Key)
	if err != nil {
		return fmt.Errorf("postgres: seal the device key: %w", err)
	}
	if d.Kind == "" {
		d.Kind = "mqtt"
	}
	return wrapErr("create device", r.pool.QueryRow(ctx, sqlDeviceCreate, d.HomeID, d.DeviceID, key, d.CreatedBy, d.Kind, nullJSON(d.Config)).
		Scan(&d.ID, &d.CreatedAt))
}

// ListAll implements domain.DeviceRepository.
func (r *Devices) ListAll(ctx context.Context) ([]*domain.Device, error) {
	rows, err := r.pool.Query(ctx, sqlDeviceList)
	if err != nil {
		return nil, wrapErr("list devices", err)
	}
	defer rows.Close()
	var out []*domain.Device
	for rows.Next() {
		var (
			d                             domain.Device
			key                           string
			manifestAt, stateAt, statusAt *time.Time
		)
		if err := rows.Scan(&d.ID, &d.HomeID, &d.DeviceID, &key, &d.Manifest, &manifestAt, &d.State, &stateAt,
			&d.Online, &statusAt, &d.Helpers, &d.CreatedBy, &d.CreatedAt, &d.Kind, &d.Config); err != nil {
			return nil, wrapErr("scan device", err)
		}
		if d.Key, err = r.unseal(key); err != nil {
			return nil, fmt.Errorf("postgres: unseal the key of device %s: %w", d.DeviceID, err)
		}
		d.ManifestAt, d.StateAt, d.StatusAt = deref(manifestAt), deref(stateAt), deref(statusAt)
		out = append(out, &d)
	}
	return out, wrapErr("list devices", rows.Err())
}

func deref(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// SetKey implements domain.DeviceRepository.
func (r *Devices) SetKey(ctx context.Context, id int64, key string) error {
	sealed, err := r.seal(key)
	if err != nil {
		return fmt.Errorf("postgres: seal the device key: %w", err)
	}
	return execAffecting(ctx, r.pool, "set device key", sqlDeviceKey, id, sealed)
}

// SetManifest implements domain.DeviceRepository.
func (r *Devices) SetManifest(ctx context.Context, id int64, manifest []byte, at time.Time) error {
	return execAffecting(ctx, r.pool, "set device manifest", sqlDeviceManifest, id, manifest, at)
}

// SetState implements domain.DeviceRepository.
func (r *Devices) SetState(ctx context.Context, id int64, state []byte, at time.Time) error {
	return execAffecting(ctx, r.pool, "set device state", sqlDeviceState, id, state, at)
}

// SetOnline implements domain.DeviceRepository.
func (r *Devices) SetOnline(ctx context.Context, id int64, online bool, at time.Time) error {
	return execAffecting(ctx, r.pool, "set device online", sqlDeviceOnline, id, online, at)
}

// SetHelpers implements domain.DeviceRepository.
func (r *Devices) SetHelpers(ctx context.Context, id int64, actions []string) error {
	if actions == nil {
		actions = []string{}
	}
	return execAffecting(ctx, r.pool, "set device helpers", sqlDeviceHelpers, id, actions)
}

// SetConfig implements domain.DeviceRepository.
func (r *Devices) SetConfig(ctx context.Context, id int64, config []byte) error {
	return execAffecting(ctx, r.pool, "set device config", sqlDeviceConfig, id, nullJSON(config))
}

// nullJSON stores an empty JSON value as NULL.
func nullJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

// Delete implements domain.DeviceRepository.
func (r *Devices) Delete(ctx context.Context, homeID, id int64) error {
	return execAffecting(ctx, r.pool, "delete device", sqlDeviceDelete, homeID, id)
}
