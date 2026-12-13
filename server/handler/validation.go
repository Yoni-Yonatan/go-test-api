package handler

import (
	"errors"
	"fmt"
	"strings"
)

var (
	ErrInvalidCurrency = errors.New("currency must be USD or ETB")
	ErrInvalidAmount   = errors.New("amount must be between 1 and 1000")
	ErrEmptyReference  = errors.New("client_reference is required")
	ErrEmptyCallback   = errors.New("callback_url is required")
)

const (
	CurrencyUSD = "USD"
	CurrencyETB = "ETB"
	MinAmount   = 1
	MaxAmount   = 1000
)

var validCurrencies = map[string]bool{
	CurrencyUSD: true,
	CurrencyETB: true,
}

func ValidateCurrency(currency string) error {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if !validCurrencies[currency] {
		return fmt.Errorf("%w: got %s", ErrInvalidCurrency, currency)
	}
	return nil
}

func ValidateAmount(amount int64) error {
	if amount < MinAmount || amount > MaxAmount {
		return fmt.Errorf("%w: got %d", ErrInvalidAmount, amount)
	}
	return nil
}

func ValidateClientReference(ref string) error {
	if strings.TrimSpace(ref) == "" {
		return ErrEmptyReference
	}
	return nil
}

func ValidateCallbackURL(url string) error {
	if strings.TrimSpace(url) == "" {
		return ErrEmptyCallback
	}
	return nil
}

func ValidatePaymentRequest(amount int64, currency, clientRef, callbackURL string) error {
	if err := ValidateAmount(amount); err != nil {
		return err
	}
	if err := ValidateCurrency(currency); err != nil {
		return err
	}
	if err := ValidateClientReference(clientRef); err != nil {
		return err
	}
	if err := ValidateCallbackURL(callbackURL); err != nil {
		return err
	}
	return nil
}