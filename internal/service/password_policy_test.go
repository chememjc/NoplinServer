package service

import "testing"

func TestValidatePassword(t *testing.T) {
	p := PasswordPolicy{MinLength: 8}
	if err := ValidatePassword("short", p); err == nil {
		t.Fatal("short password should fail")
	}
	if err := ValidatePassword("longenough", p); err != nil {
		t.Fatal(err)
	}
	p.RequireUpper = true
	p.RequireDigit = true
	if err := ValidatePassword("longenough", p); err == nil {
		t.Fatal("missing upper/digit should fail")
	}
	if err := ValidatePassword("Longen0ugh", p); err != nil {
		t.Fatal(err)
	}
	p.RequireSpecial = true
	if err := ValidatePassword("Longen0ugh", p); err == nil {
		t.Fatal("missing special should fail")
	}
	if err := ValidatePassword("Longen0ugh!", p); err != nil {
		t.Fatal(err)
	}
}
