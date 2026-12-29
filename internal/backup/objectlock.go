package backup

import (
	"errors"
	"os"
	"time"
)

var ErrMarkerDeadline = errors.New("缺少原池标识的保留期限，无法续办登记，请核对原存储并使用新的目标名称和空前缀")

var ErrObjectLock = errors.New("S3 Object Lock 未通过核验，请检查版本控制、对象保留模式、截止时间及权限")

// The SDK may retry a conditional write after a lost reply and get a
// conflict on its own marker. Verify the exact ID and retention from the
// same GET. A definitive denial or failed version check must still fail.
func (r *remoteObjects) confirmNewMarker(id string, putErr error) error {
	if putErr != nil && !errors.Is(putErr, os.ErrExist) && !errors.Is(putErr, ErrS3Transport) &&
		!errors.Is(putErr, ErrS3Unavailable) && !errors.Is(putErr, ErrS3Throttle) {
		return putErr
	}
	if err := r.checkLockedMarker(id, r.until); err != nil {
		return errors.Join(err, putErr)
	}
	return nil
}

func (r *remoteObjects) checkLockedMarker(id string, required int64) error {
	data, until, err := r.getLocked(marker, 64)
	if err != nil {
		return err
	}
	if string(data) != id {
		return errors.New("目标池标识不符或不可访问")
	}
	if required <= 0 {
		return ErrMarkerDeadline
	}
	if until < required || until <= time.Now().Unix() {
		return ErrObjectLock
	}
	return nil
}

// Part of the archive index covered by the existing signed receipt.
type objectRetention struct {
	Mode  string
	Days  int
	Until int64
}

// One proof belongs to a single archive read. Track the minimum over the
// actual GET responses, including the commit, rather than trusting the PUTs.
type lockProof struct {
	deadline, minimum, maximum int64
	count                      int
}

func (p *lockProof) observe(until int64) {
	if p.count == 0 || until < p.minimum {
		p.minimum = until
	}
	if until > p.maximum {
		p.maximum = until
	}
	p.count++
}

func (r *remoteObjects) startProof() *lockProof {
	r.proof = &lockProof{deadline: r.until}
	return r.proof
}
func (t Target) startProof(o objects) (*lockProof, error) {
	if t.ObjectLockMode == "" {
		return nil, nil
	}
	if paced, ok := o.(pacedStore); ok {
		o = paced.objects
	}
	src, ok := o.(interface{ startProof() *lockProof })
	if !ok {
		return nil, ErrObjectLock
	}
	return src.startProof(), nil
}

func (p *lockProof) verify(t Target, idx *archiveIndex, committed bool, progress ProgressFunc) error {
	if p == nil {
		return nil
	}
	lock := idx.Lock
	expected := len(idx.Parts) + 1
	if committed {
		expected++
	}
	if lock == nil || lock.Mode != t.ObjectLockMode || lock.Days != t.ObjectLockDays || lock.Until <= 0 || p.count != expected {
		return ErrObjectLock
	}
	// The signed deadline is a lower bound. The store may have extended
	// retention on every object since publication.
	if p.minimum < lock.Until {
		return ErrObjectLock
	}
	if p.minimum <= time.Now().Unix() {
		return errors.New("S3 Object Lock 已到期，请单独核对副本可恢复性")
	}
	if committed && progress != nil {
		// Cleanup must respect the last object to expire, even if the service
		// retained some objects beyond the original requested date.
		progress(CopyProgress{
			Phase:          "Object Lock 已核验至 " + time.Unix(p.minimum, 0).UTC().Format(time.RFC3339),
			ProtectedUntil: p.minimum, LockedThrough: p.maximum,
		})
	}
	return nil
}
