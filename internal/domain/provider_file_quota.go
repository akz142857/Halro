package domain

import "errors"

const (
	MaxProjectFiles     = 1_000
	MaxProjectFileBytes = 512 << 20
	MaxGlobalFiles      = 10_000
	MaxGlobalFileBytes  = 4 << 30
)

var (
	ErrProjectFileQuota = errors.New("project file storage quota exceeded")
	ErrGlobalFileQuota  = errors.New("instance file storage quota exceeded")
)

// ProviderFileUsage accounts for persisted files and in-flight upload
// reservations for one project's quota check.
type ProviderFileUsage struct {
	projectFiles, projectBytes int64
	globalFiles, globalBytes   int64
}

func (u *ProviderFileUsage) Add(resource ProviderResource, upload ProviderResource) {
	if resource.Kind != ResourceFile || resource.ID == upload.ID {
		return
	}
	// An expired object still occupies disk until the reaper removes it.
	if !resource.ExpiresAt.After(upload.UpdatedAt) && resource.ObjectPath == "" {
		return
	}
	bytes := min(max(resource.ObjectBytes, 0), MaxGlobalFileBytes+1)
	u.globalFiles++
	u.globalBytes = min(u.globalBytes+bytes, MaxGlobalFileBytes+1)
	if resource.ProjectID == upload.ProjectID {
		u.projectFiles++
		u.projectBytes = min(u.projectBytes+bytes, MaxProjectFileBytes+1)
	}
}

func (u ProviderFileUsage) Check(uploadBytes int64) error {
	if u.projectFiles >= MaxProjectFiles || uploadBytes > MaxProjectFileBytes-u.projectBytes {
		return ErrProjectFileQuota
	}
	if u.globalFiles >= MaxGlobalFiles || uploadBytes > MaxGlobalFileBytes-u.globalBytes {
		return ErrGlobalFileQuota
	}
	return nil
}

// UnusedFileReservation identifies a file reservation that never reached an
// upstream and has no recorded object. Its expiry can release the idempotency key.
func (r ProviderResource) UnusedFileReservation() bool {
	return r.Kind == ResourceFile && r.CreationStatus == "reserved" &&
		r.UpstreamID == "" && r.ObjectPath == "" && r.InputObjectPath == ""
}
