package rtabi

// Phase 3 / v2.2 inline property and global caches (QJSAOTPropIC, 4-way
// polymorphic, 64 bytes per site = four 16-byte QJSAOTPropICEntry records at
// +0, +16, +32, +48):
//
//	+0  shape_id    (u32): 0 = empty, 0xFFFFFFFF = megamorphic, 1..0xFFFFFFFE = valid
//	                       (or global_var_obj shape_id for global IC)
//	+4  slot_offset (u32): byte offset into holder->prop
//	+8  proto_epoch (u32): JSRuntime.proto_epoch at fill (0 for own overwrite;
//	                       global_obj shape_id for global_obj IC)
//	+12 holder_ptr  (u32): 0 = own data property / global_obj IC;
//	                       1 = global_var_obj IC;
//	                       JSObject* proto holder for get_field proto IC
//
// ABA & GC safety:
//   - sid == 0 always misses (cannot match empty slot 0 or post-overflow shapes).
//   - Valid sid in 1..0xFFFFFFFE never matches megamorphic 0xFFFFFFFF.
//   - Prototype hits verify both sid and rt->proto_epoch before dereferencing holder_ptr.
//   - Global IC hits verify both global_var_obj and global_obj shape_ids plus TDZ
//     (JS_UNINITIALIZED) on lexical global_var_obj entries.

// PropICSize is the per-site QJSAOTPropIC size in bytes (4-way × 16 bytes).
const PropICSize uint32 = 64

// StringICShapeID is the sentinel QJSAOTPropICEntry.shape_id cached by
// qjs_rt_get_field_ic for primitive string/rope method lookups on
// String.prototype (aligned with QJS_AOT_IC_STRING_SHAPE in aot_rt_abi.c).
const StringICShapeID uint32 = 0xFFFFFFFE

// Field offsets within one 16-byte QJSAOTPropICEntry.
const (
	PropICEntrySize uint32 = 16
	OffICShapeID    uint32 = 0
	OffICSlotOffset uint32 = 4
	OffICProtoEpoch uint32 = 8
	OffICHolderPtr  uint32 = 12
)

// Observed value-tag bitmask stored in QJSAOTPropICEntry.proto_epoch when
// holder_ptr == 0 (own data property GetField). Matches qjs_rt_get_field_ic.
const (
	ValHintInt     uint8 = 1 << 0 // observed JS_TAG_INT
	ValHintFloat64 uint8 = 1 << 1 // observed JS_TAG_FLOAT64
	ValHintOther   uint8 = 1 << 2 // observed non-numeric value
)

// SiteKind classifies one IC-bearing bytecode instruction for runtime feedback
// extraction.
type SiteKind uint8

const (
	SiteGetField SiteKind = iota + 1
	SiteGetField2
	SitePutField
	SiteGetVar
	SitePutVar
	SiteInstanceof
	SiteCall
	SiteGetLength
)
