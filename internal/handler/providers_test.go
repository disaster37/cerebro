package handler

import "cerebro/internal/domain"

// staticSecret is a SecretProvider stub for handler tests.
type staticSecret string

func (s staticSecret) Secret() string { return string(s) }

// staticConfigStatus is a ConfigStatusProvider stub for handler tests.
type staticConfigStatus struct{ status domain.ConfigStatus }

func (s staticConfigStatus) ConfigStatus() domain.ConfigStatus { return s.status }
