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

// AgedRefreshProvider 声明「长寿命 sign-in 在上次续期满一天后也提前续期」
// （WorkBuddy 官方客户端行为：每次续期换发新的 refresh token 并重开 ≥30 天窗口，
// 一个月内用过一次的账号永远不会被登出）。
type AgedRefreshProvider interface {
	AgedRefresh(a *auth.Auth) bool
}

func NeedsRenewal(a *auth.Auth, up QueryClient, within time.Duration) bool {
	if a == nil {
		return false
	}
	if p, ok := up.(RefreshLeadProvider); ok {
		within = max(within, p.RefreshLead(a))
	}
	if a.NeedsRefresh(within) {
		return true
	}
	if p, ok := up.(AgedRefreshProvider); ok {
		return p.AgedRefresh(a)
	}
	return false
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
