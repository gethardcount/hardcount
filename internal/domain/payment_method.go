package domain

// ChargeablePaymentMethodType is the one payment method type Hardcount
// charges: every charge asks Stripe for payment_method_types ["card"].
const ChargeablePaymentMethodType = "card"

// PaymentMethodChargeable reports whether Hardcount can charge a saved
// payment method whose Stripe type is typ. Only a chargeable method can be a
// customer's default, the method every charge uses.
func PaymentMethodChargeable(typ string) bool { return typ == ChargeablePaymentMethodType }
