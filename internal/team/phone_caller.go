package team

import "context"

type phoneDeviceKey struct{}

// WithPhoneDevice binds the verified link device to a team call.
func WithPhoneDevice(ctx context.Context, deviceID string) context.Context {
	return context.WithValue(ctx, phoneDeviceKey{}, deviceID)
}

// PhoneDevice reads the identity given to a call by the phone link.
func PhoneDevice(ctx context.Context) string {
	id, _ := ctx.Value(phoneDeviceKey{}).(string)
	return id
}
