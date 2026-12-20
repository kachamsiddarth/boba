package main

import "errors"

// Add returns the sum of a and b.
func Add(a, b int) int {
    return a + b
}

// Subtract returns the result of a minus b.
func Subtract(a, b int) int {
    return a - b
}

// Multiply returns the product of a and b.
func Multiply(a, b int) int {
    return a * b
}

// Divide returns the integer division of a by b.
// If b is zero, it returns an error.
func Divide(a, b int) (int, error) {
    if b == 0 {
        return 0, errors.New("division by zero")
    }
    return a / b, nil
}
