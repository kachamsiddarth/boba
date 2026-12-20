package main

import "testing"

func TestAdd(t *testing.T) {
    if got := Add(2, 3); got != 5 {
        t.Fatalf("Add(2,3) = %d; want 5", got)
    }
}

func TestSubtract(t *testing.T) {
    if got := Subtract(5, 3); got != 2 {
        t.Fatalf("Subtract(5,3) = %d; want 2", got)
    }
}

func TestMultiply(t *testing.T) {
    if got := Multiply(4, 5); got != 20 {
        t.Fatalf("Multiply(4,5) = %d; want 20", got)
    }
}

func TestDivide(t *testing.T) {
    if got, err := Divide(10, 2); err != nil || got != 5 {
        t.Fatalf("Divide(10,2) = %d, %v; want 5, nil", got, err)
    }
}

func TestDivideByZero(t *testing.T) {
    if _, err := Divide(10, 0); err == nil {
        t.Fatalf("Divide by zero should return error")
    }
}
