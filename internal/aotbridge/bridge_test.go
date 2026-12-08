package aotbridge

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestABIOffsetsLayoutMatchesSpec(t *testing.T) {
	t.Parallel()

	// Pin exact field count and key index positions matching internal/qjswasm/aot_rt.c.
	assert.Equal(t, 77, abiFieldCount)
	assert.Equal(t, 4, abiJSValueSize)
	assert.Equal(t, 5, abiTagFirst)
	assert.Equal(t, 8, abiTagStringRope)
	assert.Equal(t, 9, abiTagObject)
	assert.Equal(t, 16, abiTagException)
	assert.Equal(t, 19, abiFloat64TagAddend)
	assert.Equal(t, 20, abiObjClassID)
	assert.Equal(t, 37, abiObjFuncHomeObject)
	assert.Equal(t, 38, abiPropertySize)
	assert.Equal(t, 44, abiBytecodeBuf)
	assert.Equal(t, 46, abiBytecodeCPool)
	assert.Equal(t, 47, abiBytecodeAOTSlot)
	assert.Equal(t, 48, abiBytecodeAOTIC)
	assert.Equal(t, 60, abiPropICSize)
	assert.Equal(t, 61, abiRefcountNegOffset)
	assert.Equal(t, 62, abiClassObject)
	assert.Equal(t, 65, abiClassUint8CArray)
	assert.Equal(t, 76, abiClassFloat64Array)
}

func TestParseABIOffsets(t *testing.T) {
	t.Parallel()

	raw := make([]uint32, abiFieldCount)
	raw[0] = ABIVersion
	raw[1] = abiFieldCount
	raw[abiJSValueSize] = 8
	raw[abiTagFirst] = uint32(int32ToU32(-9))
	raw[abiTagObject] = uint32(int32ToU32(-1))
	raw[abiTagException] = 6
	raw[abiPropICSize] = 16
	raw[abiClassFloat64Array] = 35

	hash := ComputeABIHash(raw)
	raw[2] = uint32(hash)
	raw[3] = uint32(hash >> 32)

	abi, err := ParseABIOffsets(raw)
	require.NoError(t, err)
	assert.Equal(t, uint32(ABIVersion), abi.Version)
	assert.Equal(t, uint32(abiFieldCount), abi.FieldCount)
	assert.Equal(t, hash, abi.Hash)
	assert.Equal(t, uint32(8), abi.JSValueSize)
	assert.Equal(t, int32(-9), abi.TagFirst)
	assert.Equal(t, int32(-1), abi.TagObject)
	assert.Equal(t, int32(6), abi.TagException)
	assert.Equal(t, uint32(16), abi.PropICSize)
	assert.Equal(t, uint32(35), abi.ClassFloat64Array)

	t.Run("Truncated", func(t *testing.T) {
		t.Parallel()

		_, err := ParseABIOffsets(raw[:10])
		require.ErrorIs(t, err, ErrABIMismatch)
	})

	t.Run("BadVersion", func(t *testing.T) {
		t.Parallel()

		bad := append([]uint32(nil), raw...)
		bad[0] = 99
		_, err := ParseABIOffsets(bad)
		require.ErrorIs(t, err, ErrABIMismatch)
	})

	t.Run("BadHash", func(t *testing.T) {
		t.Parallel()

		bad := append([]uint32(nil), raw...)
		bad[2] ^= 1
		_, err := ParseABIOffsets(bad)
		require.ErrorIs(t, err, ErrABIMismatch)
	})

	t.Run("FieldCountMismatch", func(t *testing.T) {
		t.Parallel()

		bad := append([]uint32(nil), raw...)
		bad[1] = abiFieldCount + 1
		_, err := ParseABIOffsets(bad)
		require.ErrorIs(t, err, ErrABIMismatch)
	})
}

func int32ToU32(v int32) uint32 { return uint32(v) }
