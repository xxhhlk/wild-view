package doubao

import "wild-view/internal/auth"

// VerifyCookie 校验一份 Cookie 是否真的是可用登录态。
//
// 判据用额度接口：它需要登录态、无副作用（不发对话、不触发发放），
// 比「Cookie 里有没有 sessionid」强——后者在部分流程下会拿到预登录凭据。
func VerifyCookie(cookie string) error {
	if SessionIDOf(cookie) == "" {
		return &CookieError{Msg: "Cookie 里没有 sessionid"}
	}
	c := New()
	dev, webID, fp := DeviceParamsOf(cookie, "", "", "")
	if _, err := c.UserResource(authWithCookie(cookie, dev, webID, fp)); err != nil {
		return &CookieError{Msg: "Cookie 校验未通过（额度接口）: " + err.Error()}
	}
	return nil
}

// CookieError Cookie 不可用（面板可直接展示给用户）。
type CookieError struct{ Msg string }

func (e *CookieError) Error() string { return e.Msg }

// authWithCookie 由裸 Cookie 构造一个最小凭据（供包内校验用）。
func authWithCookie(cookie, deviceID, webID, fp string) *auth.Auth {
	return &auth.Auth{
		Kind:        "doubao",
		AccessToken: cookie,
		Extra: map[string]string{
			ExtraCookie:   cookie,
			ExtraDeviceID: deviceID,
			ExtraWebID:    webID,
			ExtraFP:       fp,
		},
	}
}
