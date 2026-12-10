package rollout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Where the sync lease lives. kube-system exists from the first boot, before Flux has
// made any namespace.
const (
	LeaseNamespace = "kube-system"
	LeaseName      = "thyra-sync"
	leaseDuration  = 2 * time.Minute
)

// ErrLeaseHeld means another Thyra is syncing this cluster.
var ErrLeaseHeld = errors.New("another Thyra is syncing this cluster")

// acquireLease takes the cluster's sync lease for holder and renews it until release is
// called. During a handover two Thyras can see the same cluster, one on the laptop and
// one in it; the lease keeps them from rolling out at the same time.
//
// Before the cluster exists there is no API to hold a lease in. A Kubernetes API that
// can't be reached is logged and the sync goes on; one that answers with an error stops
// it.
func acquireLease(ctx context.Context, kube kubernetes.Interface, holder string, log *slog.Logger) (func(), error) {
	leases := kube.CoordinationV1().Leases(LeaseNamespace)
	now := metav1.NewMicroTime(time.Now())
	seconds := int32(leaseDuration / time.Second)

	l, err := leases.Get(ctx, LeaseName, metav1.GetOptions{})

	switch {
	case apierrors.IsNotFound(err):
		l, err = leases.Create(ctx, &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: LeaseName, Namespace: LeaseNamespace},
			Spec: coordinationv1.LeaseSpec{
				HolderIdentity: &holder, LeaseDurationSeconds: &seconds, AcquireTime: &now, RenewTime: &now,
			},
		}, metav1.CreateOptions{})
	case err == nil:
		if h := l.Spec.HolderIdentity; h != nil && *h != "" && *h != holder && l.Spec.RenewTime != nil &&
			l.Spec.LeaseDurationSeconds != nil &&
			time.Since(l.Spec.RenewTime.Time) < time.Duration(*l.Spec.LeaseDurationSeconds)*time.Second {
			return nil, fmt.Errorf("%w: %s holds %s/%s", ErrLeaseHeld, *h, LeaseNamespace, LeaseName)
		}

		l.Spec.HolderIdentity, l.Spec.LeaseDurationSeconds, l.Spec.AcquireTime, l.Spec.RenewTime = &holder, &seconds, &now, &now
		l, err = leases.Update(ctx, l, metav1.UpdateOptions{})
	}

	var status apierrors.APIStatus

	switch {
	case err == nil:
	case apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err):
		return nil, fmt.Errorf("%w: lost the race for %s/%s", ErrLeaseHeld, LeaseNamespace, LeaseName)
	case errors.As(err, &status):
		return nil, fmt.Errorf("sync lease: %w", err)
	default:
		log.Warn("no Kubernetes API to hold the sync lease in; going on without it", "err", err)

		return func() {}, nil
	}

	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})

	go func() {
		defer close(done)

		t := time.NewTicker(leaseDuration / 4)
		defer t.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}

			renew := metav1.NewMicroTime(time.Now())
			l.Spec.RenewTime = &renew

			updated, err := leases.Update(ctx, l, metav1.UpdateOptions{})
			if err != nil {
				log.Warn("renewing the sync lease failed", "err", err)

				continue
			}

			l = updated
		}
	}()

	return func() {
		cancel()
		<-done

		empty := ""
		l.Spec.HolderIdentity = &empty

		releaseCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()

		if _, err := leases.Update(releaseCtx, l, metav1.UpdateOptions{}); err != nil {
			log.Warn("releasing the sync lease failed; it expires by itself", "err", err)
		}
	}, nil
}
