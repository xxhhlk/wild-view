package provider

import (
	"errors"
	"fmt"
	"time"

	"wild-view/internal/auth"
)

var ErrRefreshSave = errors.New("refresh save")

type RefreshLeadProvider interface {
	RefreshLead(a *auth.Auth) time.Duration
}

func NeedsRenewal(a *auth.Auth, up QueryClient, within time.Duration) bool {
	if a == nil {
		return false
	}
	if p, ok := up.(RefreshLeadProvider); ok {
		within = max(within, p.RefreshLead(a))
	}
	return a.NeedsRefresh(within)
}

func RenewIfNeeded(a *auth.Auth, up QueryClient, within time.Duration) error {
	if !NeedsRenewal(a, up, within) {
		return nil
	}
	return RefreshOnce(a, func() error {
		// 在进入单飞之前，另一轮续期可能已完成并移除等待项。
		if !NeedsRenewal(a, up, within) {
			return nil
		}
		if err := up.RefreshToken(a); err != nil {
			return err
		}
		if err := a.SaveAtomic(); err != nil {
			return fmt.Errorf("%w: %w", ErrRefreshSave, err)
		}
		return nil
	})
}
