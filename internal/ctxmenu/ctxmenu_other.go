//go:build !windows

package ctxmenu

import "errors"

// ErrUnsupported 表示当前平台不支持右键菜单管理。
var ErrUnsupported = errors.New("ctxmenu: 右键菜单管理仅支持 Windows")

// ReadStyle 在非 Windows 上不支持。
func ReadStyle() (StyleState, error) { return StyleState{}, ErrUnsupported }

// SetStyle 在非 Windows 上不支持。
func SetStyle(style Style, allUsers bool) error { return ErrUnsupported }

// List 在非 Windows 上不支持。
func List() ([]Item, error) { return nil, ErrUnsupported }

// Hide 在非 Windows 上不支持。
func Hide(id string) error { return ErrUnsupported }

// Show 在非 Windows 上不支持。
func Show(id string) error { return ErrUnsupported }
