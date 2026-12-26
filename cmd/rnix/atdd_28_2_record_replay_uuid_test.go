package main

import "testing"

// ---------------------------------------------------------------------------
// AC-4: isUUIDDir — identifies UUID-format directory names
// ---------------------------------------------------------------------------

func TestATDD28_2_AC4_IsUUIDDir_ValidUUID(t *testing.T) {
	if !isUUIDDir("019576f2-1234-7def-8abc-def012345678") {
		t.Fatal("AC-4: should recognize valid UUID v7 directory name")
	}
}

func TestATDD28_2_AC4_IsUUIDDir_ValidUUID4(t *testing.T) {
	if !isUUIDDir("550e8400-e29b-41d4-a716-446655440000") {
		t.Fatal("AC-4: should recognize valid UUID v4 directory name")
	}
}

func TestATDD28_2_AC4_IsUUIDDir_NumericPID(t *testing.T) {
	if isUUIDDir("42") {
		t.Fatal("AC-4: numeric PID directory should NOT be identified as UUID")
	}
}

func TestATDD28_2_AC4_IsUUIDDir_InvalidString(t *testing.T) {
	if isUUIDDir("not-a-uuid") {
		t.Fatal("AC-4: arbitrary string should NOT be identified as UUID")
	}
}

func TestATDD28_2_AC4_IsUUIDDir_Empty(t *testing.T) {
	if isUUIDDir("") {
		t.Fatal("AC-4: empty string should NOT be identified as UUID")
	}
}
