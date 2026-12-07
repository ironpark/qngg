// Code generated from qjswasm/quickjs/quickjs-opcode.h and quickjs-atom.h; DO NOT EDIT.
package aot

const bcVersion = 29

type opFmt uint8

const (
	fmt_none opFmt = iota
	fmt_none_int
	fmt_none_loc
	fmt_none_arg
	fmt_none_var_ref
	fmt_u8
	fmt_i8
	fmt_loc8
	fmt_const8
	fmt_label8
	fmt_u16
	fmt_i16
	fmt_label16
	fmt_npop
	fmt_npopx
	fmt_npop_u16
	fmt_loc
	fmt_arg
	fmt_var_ref
	fmt_u32
	fmt_u32x2
	fmt_i32
	fmt_const
	fmt_label
	fmt_atom
	fmt_atom_u8
	fmt_atom_u16
	fmt_atom_label_u8
	fmt_atom_label_u16
	fmt_label_u16
)

type opcode uint8

const (
	op_invalid opcode = iota
	op_push_i32
	op_push_const
	op_fclosure
	op_push_atom_value
	op_private_symbol
	op_undefined
	op_null
	op_push_this
	op_push_false
	op_push_true
	op_object
	op_special_object
	op_rest
	op_drop
	op_nip
	op_nip1
	op_dup
	op_dup1
	op_dup2
	op_dup3
	op_insert2
	op_insert3
	op_insert4
	op_perm3
	op_perm4
	op_perm5
	op_swap
	op_swap2
	op_rot3l
	op_rot3r
	op_rot4l
	op_rot5l
	op_call_constructor
	op_call
	op_tail_call
	op_call_method
	op_tail_call_method
	op_array_from
	op_apply
	op_return
	op_return_undef
	op_check_ctor_return
	op_check_ctor
	op_init_ctor
	op_check_brand
	op_add_brand
	op_return_async
	op_throw
	op_throw_error
	op_eval
	op_apply_eval
	op_regexp
	op_get_super
	op_import
	op_get_var_undef
	op_get_var
	op_put_var
	op_put_var_init
	op_get_ref_value
	op_put_ref_value
	op_define_var
	op_check_define_var
	op_define_func
	op_get_field
	op_get_field2
	op_put_field
	op_get_private_field
	op_put_private_field
	op_define_private_field
	op_get_array_el
	op_get_array_el2
	op_put_array_el
	op_get_super_value
	op_put_super_value
	op_define_field
	op_set_name
	op_set_name_computed
	op_set_proto
	op_set_home_object
	op_define_array_el
	op_append
	op_copy_data_properties
	op_define_method
	op_define_method_computed
	op_define_class
	op_define_class_computed
	op_get_loc
	op_put_loc
	op_set_loc
	op_get_arg
	op_put_arg
	op_set_arg
	op_get_var_ref
	op_put_var_ref
	op_set_var_ref
	op_set_loc_uninitialized
	op_get_loc_check
	op_put_loc_check
	op_put_loc_check_init
	op_get_var_ref_check
	op_put_var_ref_check
	op_put_var_ref_check_init
	op_close_loc
	op_if_false
	op_if_true
	op_goto
	op_catch
	op_gosub
	op_ret
	op_nip_catch
	op_check_object
	op_to_object
	op_to_propkey
	op_to_propkey2
	op_with_get_var
	op_with_put_var
	op_with_delete_var
	op_with_make_ref
	op_with_get_ref
	op_with_get_ref_undef
	op_make_loc_ref
	op_make_arg_ref
	op_make_var_ref_ref
	op_make_var_ref
	op_for_in_start
	op_for_of_start
	op_for_await_of_start
	op_for_in_next
	op_for_of_next
	op_iterator_get_value_done
	op_iterator_close
	op_iterator_next
	op_iterator_call
	op_initial_yield
	op_yield
	op_yield_star
	op_async_yield_star
	op_await
	op_neg
	op_plus
	op_dec
	op_inc
	op_post_dec
	op_post_inc
	op_dec_loc
	op_inc_loc
	op_add_loc
	op_not
	op_lnot
	op_typeof
	op_delete
	op_delete_var
	op_mul
	op_div
	op_mod
	op_add
	op_sub
	op_shl
	op_sar
	op_shr
	op_and
	op_xor
	op_or
	op_pow
	op_lt
	op_lte
	op_gt
	op_gte
	op_instanceof
	op_in
	op_eq
	op_neq
	op_strict_eq
	op_strict_neq
	op_is_undefined_or_null
	op_private_in
	op_push_bigint_i32
	op_using_dispose_init
	op_using_dispose
	op_using_dispose_async
	op_using_dispose_merge
	op_using_dispose_end
	op_using_check
	op_nop
	op_push_minus1
	op_push_0
	op_push_1
	op_push_2
	op_push_3
	op_push_4
	op_push_5
	op_push_6
	op_push_7
	op_push_i8
	op_push_i16
	op_push_const8
	op_fclosure8
	op_push_empty_string
	op_get_loc8
	op_put_loc8
	op_set_loc8
	op_get_loc0_loc1
	op_get_loc0
	op_get_loc1
	op_get_loc2
	op_get_loc3
	op_put_loc0
	op_put_loc1
	op_put_loc2
	op_put_loc3
	op_set_loc0
	op_set_loc1
	op_set_loc2
	op_set_loc3
	op_get_arg0
	op_get_arg1
	op_get_arg2
	op_get_arg3
	op_put_arg0
	op_put_arg1
	op_put_arg2
	op_put_arg3
	op_set_arg0
	op_set_arg1
	op_set_arg2
	op_set_arg3
	op_get_var_ref0
	op_get_var_ref1
	op_get_var_ref2
	op_get_var_ref3
	op_put_var_ref0
	op_put_var_ref1
	op_put_var_ref2
	op_put_var_ref3
	op_set_var_ref0
	op_set_var_ref1
	op_set_var_ref2
	op_set_var_ref3
	op_get_length
	op_if_false8
	op_if_true8
	op_goto8
	op_goto16
	op_call0
	op_call1
	op_call2
	op_call3
	op_is_undefined
	op_is_null
	op_typeof_is_undefined
	op_typeof_is_function
	op_COUNT
)

type opInfo struct {
	name  string
	size  uint8
	npop  uint8
	npush uint8
	fmt   opFmt
}

var opTable = [op_COUNT]opInfo{
	op_invalid:                 {name: "invalid", size: 1, npop: 0, npush: 0, fmt: fmt_none},
	op_push_i32:                {name: "push_i32", size: 5, npop: 0, npush: 1, fmt: fmt_i32},
	op_push_const:              {name: "push_const", size: 5, npop: 0, npush: 1, fmt: fmt_const},
	op_fclosure:                {name: "fclosure", size: 5, npop: 0, npush: 1, fmt: fmt_const},
	op_push_atom_value:         {name: "push_atom_value", size: 5, npop: 0, npush: 1, fmt: fmt_atom},
	op_private_symbol:          {name: "private_symbol", size: 5, npop: 0, npush: 1, fmt: fmt_atom},
	op_undefined:               {name: "undefined", size: 1, npop: 0, npush: 1, fmt: fmt_none},
	op_null:                    {name: "null", size: 1, npop: 0, npush: 1, fmt: fmt_none},
	op_push_this:               {name: "push_this", size: 1, npop: 0, npush: 1, fmt: fmt_none},
	op_push_false:              {name: "push_false", size: 1, npop: 0, npush: 1, fmt: fmt_none},
	op_push_true:               {name: "push_true", size: 1, npop: 0, npush: 1, fmt: fmt_none},
	op_object:                  {name: "object", size: 1, npop: 0, npush: 1, fmt: fmt_none},
	op_special_object:          {name: "special_object", size: 2, npop: 0, npush: 1, fmt: fmt_u8},
	op_rest:                    {name: "rest", size: 3, npop: 0, npush: 1, fmt: fmt_u16},
	op_drop:                    {name: "drop", size: 1, npop: 1, npush: 0, fmt: fmt_none},
	op_nip:                     {name: "nip", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_nip1:                    {name: "nip1", size: 1, npop: 3, npush: 2, fmt: fmt_none},
	op_dup:                     {name: "dup", size: 1, npop: 1, npush: 2, fmt: fmt_none},
	op_dup1:                    {name: "dup1", size: 1, npop: 2, npush: 3, fmt: fmt_none},
	op_dup2:                    {name: "dup2", size: 1, npop: 2, npush: 4, fmt: fmt_none},
	op_dup3:                    {name: "dup3", size: 1, npop: 3, npush: 6, fmt: fmt_none},
	op_insert2:                 {name: "insert2", size: 1, npop: 2, npush: 3, fmt: fmt_none},
	op_insert3:                 {name: "insert3", size: 1, npop: 3, npush: 4, fmt: fmt_none},
	op_insert4:                 {name: "insert4", size: 1, npop: 4, npush: 5, fmt: fmt_none},
	op_perm3:                   {name: "perm3", size: 1, npop: 3, npush: 3, fmt: fmt_none},
	op_perm4:                   {name: "perm4", size: 1, npop: 4, npush: 4, fmt: fmt_none},
	op_perm5:                   {name: "perm5", size: 1, npop: 5, npush: 5, fmt: fmt_none},
	op_swap:                    {name: "swap", size: 1, npop: 2, npush: 2, fmt: fmt_none},
	op_swap2:                   {name: "swap2", size: 1, npop: 4, npush: 4, fmt: fmt_none},
	op_rot3l:                   {name: "rot3l", size: 1, npop: 3, npush: 3, fmt: fmt_none},
	op_rot3r:                   {name: "rot3r", size: 1, npop: 3, npush: 3, fmt: fmt_none},
	op_rot4l:                   {name: "rot4l", size: 1, npop: 4, npush: 4, fmt: fmt_none},
	op_rot5l:                   {name: "rot5l", size: 1, npop: 5, npush: 5, fmt: fmt_none},
	op_call_constructor:        {name: "call_constructor", size: 3, npop: 2, npush: 1, fmt: fmt_npop},
	op_call:                    {name: "call", size: 3, npop: 1, npush: 1, fmt: fmt_npop},
	op_tail_call:               {name: "tail_call", size: 3, npop: 1, npush: 0, fmt: fmt_npop},
	op_call_method:             {name: "call_method", size: 3, npop: 2, npush: 1, fmt: fmt_npop},
	op_tail_call_method:        {name: "tail_call_method", size: 3, npop: 2, npush: 0, fmt: fmt_npop},
	op_array_from:              {name: "array_from", size: 3, npop: 0, npush: 1, fmt: fmt_npop},
	op_apply:                   {name: "apply", size: 3, npop: 3, npush: 1, fmt: fmt_u16},
	op_return:                  {name: "return", size: 1, npop: 1, npush: 0, fmt: fmt_none},
	op_return_undef:            {name: "return_undef", size: 1, npop: 0, npush: 0, fmt: fmt_none},
	op_check_ctor_return:       {name: "check_ctor_return", size: 1, npop: 1, npush: 2, fmt: fmt_none},
	op_check_ctor:              {name: "check_ctor", size: 1, npop: 0, npush: 0, fmt: fmt_none},
	op_init_ctor:               {name: "init_ctor", size: 1, npop: 0, npush: 1, fmt: fmt_none},
	op_check_brand:             {name: "check_brand", size: 1, npop: 2, npush: 2, fmt: fmt_none},
	op_add_brand:               {name: "add_brand", size: 1, npop: 2, npush: 0, fmt: fmt_none},
	op_return_async:            {name: "return_async", size: 1, npop: 1, npush: 0, fmt: fmt_none},
	op_throw:                   {name: "throw", size: 1, npop: 1, npush: 0, fmt: fmt_none},
	op_throw_error:             {name: "throw_error", size: 6, npop: 0, npush: 0, fmt: fmt_atom_u8},
	op_eval:                    {name: "eval", size: 5, npop: 1, npush: 1, fmt: fmt_npop_u16},
	op_apply_eval:              {name: "apply_eval", size: 3, npop: 2, npush: 1, fmt: fmt_u16},
	op_regexp:                  {name: "regexp", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_get_super:               {name: "get_super", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_import:                  {name: "import", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_get_var_undef:           {name: "get_var_undef", size: 5, npop: 0, npush: 1, fmt: fmt_atom},
	op_get_var:                 {name: "get_var", size: 5, npop: 0, npush: 1, fmt: fmt_atom},
	op_put_var:                 {name: "put_var", size: 5, npop: 1, npush: 0, fmt: fmt_atom},
	op_put_var_init:            {name: "put_var_init", size: 5, npop: 1, npush: 0, fmt: fmt_atom},
	op_get_ref_value:           {name: "get_ref_value", size: 1, npop: 2, npush: 3, fmt: fmt_none},
	op_put_ref_value:           {name: "put_ref_value", size: 1, npop: 3, npush: 0, fmt: fmt_none},
	op_define_var:              {name: "define_var", size: 6, npop: 0, npush: 0, fmt: fmt_atom_u8},
	op_check_define_var:        {name: "check_define_var", size: 6, npop: 0, npush: 0, fmt: fmt_atom_u8},
	op_define_func:             {name: "define_func", size: 6, npop: 1, npush: 0, fmt: fmt_atom_u8},
	op_get_field:               {name: "get_field", size: 5, npop: 1, npush: 1, fmt: fmt_atom},
	op_get_field2:              {name: "get_field2", size: 5, npop: 1, npush: 2, fmt: fmt_atom},
	op_put_field:               {name: "put_field", size: 5, npop: 2, npush: 0, fmt: fmt_atom},
	op_get_private_field:       {name: "get_private_field", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_put_private_field:       {name: "put_private_field", size: 1, npop: 3, npush: 0, fmt: fmt_none},
	op_define_private_field:    {name: "define_private_field", size: 1, npop: 3, npush: 1, fmt: fmt_none},
	op_get_array_el:            {name: "get_array_el", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_get_array_el2:           {name: "get_array_el2", size: 1, npop: 2, npush: 2, fmt: fmt_none},
	op_put_array_el:            {name: "put_array_el", size: 1, npop: 3, npush: 0, fmt: fmt_none},
	op_get_super_value:         {name: "get_super_value", size: 1, npop: 3, npush: 1, fmt: fmt_none},
	op_put_super_value:         {name: "put_super_value", size: 1, npop: 4, npush: 0, fmt: fmt_none},
	op_define_field:            {name: "define_field", size: 5, npop: 2, npush: 1, fmt: fmt_atom},
	op_set_name:                {name: "set_name", size: 5, npop: 1, npush: 1, fmt: fmt_atom},
	op_set_name_computed:       {name: "set_name_computed", size: 1, npop: 2, npush: 2, fmt: fmt_none},
	op_set_proto:               {name: "set_proto", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_set_home_object:         {name: "set_home_object", size: 1, npop: 2, npush: 2, fmt: fmt_none},
	op_define_array_el:         {name: "define_array_el", size: 1, npop: 3, npush: 2, fmt: fmt_none},
	op_append:                  {name: "append", size: 1, npop: 3, npush: 2, fmt: fmt_none},
	op_copy_data_properties:    {name: "copy_data_properties", size: 2, npop: 3, npush: 3, fmt: fmt_u8},
	op_define_method:           {name: "define_method", size: 6, npop: 2, npush: 1, fmt: fmt_atom_u8},
	op_define_method_computed:  {name: "define_method_computed", size: 2, npop: 3, npush: 1, fmt: fmt_u8},
	op_define_class:            {name: "define_class", size: 6, npop: 2, npush: 2, fmt: fmt_atom_u8},
	op_define_class_computed:   {name: "define_class_computed", size: 6, npop: 3, npush: 3, fmt: fmt_atom_u8},
	op_get_loc:                 {name: "get_loc", size: 3, npop: 0, npush: 1, fmt: fmt_loc},
	op_put_loc:                 {name: "put_loc", size: 3, npop: 1, npush: 0, fmt: fmt_loc},
	op_set_loc:                 {name: "set_loc", size: 3, npop: 1, npush: 1, fmt: fmt_loc},
	op_get_arg:                 {name: "get_arg", size: 3, npop: 0, npush: 1, fmt: fmt_arg},
	op_put_arg:                 {name: "put_arg", size: 3, npop: 1, npush: 0, fmt: fmt_arg},
	op_set_arg:                 {name: "set_arg", size: 3, npop: 1, npush: 1, fmt: fmt_arg},
	op_get_var_ref:             {name: "get_var_ref", size: 3, npop: 0, npush: 1, fmt: fmt_var_ref},
	op_put_var_ref:             {name: "put_var_ref", size: 3, npop: 1, npush: 0, fmt: fmt_var_ref},
	op_set_var_ref:             {name: "set_var_ref", size: 3, npop: 1, npush: 1, fmt: fmt_var_ref},
	op_set_loc_uninitialized:   {name: "set_loc_uninitialized", size: 3, npop: 0, npush: 0, fmt: fmt_loc},
	op_get_loc_check:           {name: "get_loc_check", size: 3, npop: 0, npush: 1, fmt: fmt_loc},
	op_put_loc_check:           {name: "put_loc_check", size: 3, npop: 1, npush: 0, fmt: fmt_loc},
	op_put_loc_check_init:      {name: "put_loc_check_init", size: 3, npop: 1, npush: 0, fmt: fmt_loc},
	op_get_var_ref_check:       {name: "get_var_ref_check", size: 3, npop: 0, npush: 1, fmt: fmt_var_ref},
	op_put_var_ref_check:       {name: "put_var_ref_check", size: 3, npop: 1, npush: 0, fmt: fmt_var_ref},
	op_put_var_ref_check_init:  {name: "put_var_ref_check_init", size: 3, npop: 1, npush: 0, fmt: fmt_var_ref},
	op_close_loc:               {name: "close_loc", size: 3, npop: 0, npush: 0, fmt: fmt_loc},
	op_if_false:                {name: "if_false", size: 5, npop: 1, npush: 0, fmt: fmt_label},
	op_if_true:                 {name: "if_true", size: 5, npop: 1, npush: 0, fmt: fmt_label},
	op_goto:                    {name: "goto", size: 5, npop: 0, npush: 0, fmt: fmt_label},
	op_catch:                   {name: "catch", size: 5, npop: 0, npush: 1, fmt: fmt_label},
	op_gosub:                   {name: "gosub", size: 5, npop: 0, npush: 0, fmt: fmt_label},
	op_ret:                     {name: "ret", size: 1, npop: 1, npush: 0, fmt: fmt_none},
	op_nip_catch:               {name: "nip_catch", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_check_object:            {name: "check_object", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_to_object:               {name: "to_object", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_to_propkey:              {name: "to_propkey", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_to_propkey2:             {name: "to_propkey2", size: 1, npop: 2, npush: 2, fmt: fmt_none},
	op_with_get_var:            {name: "with_get_var", size: 10, npop: 1, npush: 0, fmt: fmt_atom_label_u8},
	op_with_put_var:            {name: "with_put_var", size: 10, npop: 2, npush: 1, fmt: fmt_atom_label_u8},
	op_with_delete_var:         {name: "with_delete_var", size: 10, npop: 1, npush: 0, fmt: fmt_atom_label_u8},
	op_with_make_ref:           {name: "with_make_ref", size: 10, npop: 1, npush: 0, fmt: fmt_atom_label_u8},
	op_with_get_ref:            {name: "with_get_ref", size: 10, npop: 1, npush: 0, fmt: fmt_atom_label_u8},
	op_with_get_ref_undef:      {name: "with_get_ref_undef", size: 10, npop: 1, npush: 0, fmt: fmt_atom_label_u8},
	op_make_loc_ref:            {name: "make_loc_ref", size: 7, npop: 0, npush: 2, fmt: fmt_atom_u16},
	op_make_arg_ref:            {name: "make_arg_ref", size: 7, npop: 0, npush: 2, fmt: fmt_atom_u16},
	op_make_var_ref_ref:        {name: "make_var_ref_ref", size: 7, npop: 0, npush: 2, fmt: fmt_atom_u16},
	op_make_var_ref:            {name: "make_var_ref", size: 5, npop: 0, npush: 2, fmt: fmt_atom},
	op_for_in_start:            {name: "for_in_start", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_for_of_start:            {name: "for_of_start", size: 1, npop: 1, npush: 3, fmt: fmt_none},
	op_for_await_of_start:      {name: "for_await_of_start", size: 1, npop: 1, npush: 3, fmt: fmt_none},
	op_for_in_next:             {name: "for_in_next", size: 1, npop: 1, npush: 3, fmt: fmt_none},
	op_for_of_next:             {name: "for_of_next", size: 2, npop: 3, npush: 5, fmt: fmt_u8},
	op_iterator_get_value_done: {name: "iterator_get_value_done", size: 1, npop: 1, npush: 2, fmt: fmt_none},
	op_iterator_close:          {name: "iterator_close", size: 1, npop: 3, npush: 0, fmt: fmt_none},
	op_iterator_next:           {name: "iterator_next", size: 1, npop: 4, npush: 4, fmt: fmt_none},
	op_iterator_call:           {name: "iterator_call", size: 2, npop: 4, npush: 5, fmt: fmt_u8},
	op_initial_yield:           {name: "initial_yield", size: 1, npop: 0, npush: 0, fmt: fmt_none},
	op_yield:                   {name: "yield", size: 1, npop: 1, npush: 2, fmt: fmt_none},
	op_yield_star:              {name: "yield_star", size: 1, npop: 1, npush: 2, fmt: fmt_none},
	op_async_yield_star:        {name: "async_yield_star", size: 1, npop: 1, npush: 2, fmt: fmt_none},
	op_await:                   {name: "await", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_neg:                     {name: "neg", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_plus:                    {name: "plus", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_dec:                     {name: "dec", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_inc:                     {name: "inc", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_post_dec:                {name: "post_dec", size: 1, npop: 1, npush: 2, fmt: fmt_none},
	op_post_inc:                {name: "post_inc", size: 1, npop: 1, npush: 2, fmt: fmt_none},
	op_dec_loc:                 {name: "dec_loc", size: 2, npop: 0, npush: 0, fmt: fmt_loc8},
	op_inc_loc:                 {name: "inc_loc", size: 2, npop: 0, npush: 0, fmt: fmt_loc8},
	op_add_loc:                 {name: "add_loc", size: 2, npop: 1, npush: 0, fmt: fmt_loc8},
	op_not:                     {name: "not", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_lnot:                    {name: "lnot", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_typeof:                  {name: "typeof", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_delete:                  {name: "delete", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_delete_var:              {name: "delete_var", size: 5, npop: 0, npush: 1, fmt: fmt_atom},
	op_mul:                     {name: "mul", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_div:                     {name: "div", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_mod:                     {name: "mod", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_add:                     {name: "add", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_sub:                     {name: "sub", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_shl:                     {name: "shl", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_sar:                     {name: "sar", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_shr:                     {name: "shr", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_and:                     {name: "and", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_xor:                     {name: "xor", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_or:                      {name: "or", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_pow:                     {name: "pow", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_lt:                      {name: "lt", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_lte:                     {name: "lte", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_gt:                      {name: "gt", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_gte:                     {name: "gte", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_instanceof:              {name: "instanceof", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_in:                      {name: "in", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_eq:                      {name: "eq", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_neq:                     {name: "neq", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_strict_eq:               {name: "strict_eq", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_strict_neq:              {name: "strict_neq", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_is_undefined_or_null:    {name: "is_undefined_or_null", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_private_in:              {name: "private_in", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_push_bigint_i32:         {name: "push_bigint_i32", size: 5, npop: 0, npush: 1, fmt: fmt_i32},
	op_using_dispose_init:      {name: "using_dispose_init", size: 1, npop: 0, npush: 1, fmt: fmt_none},
	op_using_dispose:           {name: "using_dispose", size: 3, npop: 1, npush: 1, fmt: fmt_loc},
	op_using_dispose_async:     {name: "using_dispose_async", size: 3, npop: 0, npush: 1, fmt: fmt_loc},
	op_using_dispose_merge:     {name: "using_dispose_merge", size: 1, npop: 2, npush: 1, fmt: fmt_none},
	op_using_dispose_end:       {name: "using_dispose_end", size: 1, npop: 1, npush: 0, fmt: fmt_none},
	op_using_check:             {name: "using_check", size: 2, npop: 1, npush: 2, fmt: fmt_u8},
	op_nop:                     {name: "nop", size: 1, npop: 0, npush: 0, fmt: fmt_none},
	op_push_minus1:             {name: "push_minus1", size: 1, npop: 0, npush: 1, fmt: fmt_none_int},
	op_push_0:                  {name: "push_0", size: 1, npop: 0, npush: 1, fmt: fmt_none_int},
	op_push_1:                  {name: "push_1", size: 1, npop: 0, npush: 1, fmt: fmt_none_int},
	op_push_2:                  {name: "push_2", size: 1, npop: 0, npush: 1, fmt: fmt_none_int},
	op_push_3:                  {name: "push_3", size: 1, npop: 0, npush: 1, fmt: fmt_none_int},
	op_push_4:                  {name: "push_4", size: 1, npop: 0, npush: 1, fmt: fmt_none_int},
	op_push_5:                  {name: "push_5", size: 1, npop: 0, npush: 1, fmt: fmt_none_int},
	op_push_6:                  {name: "push_6", size: 1, npop: 0, npush: 1, fmt: fmt_none_int},
	op_push_7:                  {name: "push_7", size: 1, npop: 0, npush: 1, fmt: fmt_none_int},
	op_push_i8:                 {name: "push_i8", size: 2, npop: 0, npush: 1, fmt: fmt_i8},
	op_push_i16:                {name: "push_i16", size: 3, npop: 0, npush: 1, fmt: fmt_i16},
	op_push_const8:             {name: "push_const8", size: 2, npop: 0, npush: 1, fmt: fmt_const8},
	op_fclosure8:               {name: "fclosure8", size: 2, npop: 0, npush: 1, fmt: fmt_const8},
	op_push_empty_string:       {name: "push_empty_string", size: 1, npop: 0, npush: 1, fmt: fmt_none},
	op_get_loc8:                {name: "get_loc8", size: 2, npop: 0, npush: 1, fmt: fmt_loc8},
	op_put_loc8:                {name: "put_loc8", size: 2, npop: 1, npush: 0, fmt: fmt_loc8},
	op_set_loc8:                {name: "set_loc8", size: 2, npop: 1, npush: 1, fmt: fmt_loc8},
	op_get_loc0_loc1:           {name: "get_loc0_loc1", size: 1, npop: 0, npush: 2, fmt: fmt_none_loc},
	op_get_loc0:                {name: "get_loc0", size: 1, npop: 0, npush: 1, fmt: fmt_none_loc},
	op_get_loc1:                {name: "get_loc1", size: 1, npop: 0, npush: 1, fmt: fmt_none_loc},
	op_get_loc2:                {name: "get_loc2", size: 1, npop: 0, npush: 1, fmt: fmt_none_loc},
	op_get_loc3:                {name: "get_loc3", size: 1, npop: 0, npush: 1, fmt: fmt_none_loc},
	op_put_loc0:                {name: "put_loc0", size: 1, npop: 1, npush: 0, fmt: fmt_none_loc},
	op_put_loc1:                {name: "put_loc1", size: 1, npop: 1, npush: 0, fmt: fmt_none_loc},
	op_put_loc2:                {name: "put_loc2", size: 1, npop: 1, npush: 0, fmt: fmt_none_loc},
	op_put_loc3:                {name: "put_loc3", size: 1, npop: 1, npush: 0, fmt: fmt_none_loc},
	op_set_loc0:                {name: "set_loc0", size: 1, npop: 1, npush: 1, fmt: fmt_none_loc},
	op_set_loc1:                {name: "set_loc1", size: 1, npop: 1, npush: 1, fmt: fmt_none_loc},
	op_set_loc2:                {name: "set_loc2", size: 1, npop: 1, npush: 1, fmt: fmt_none_loc},
	op_set_loc3:                {name: "set_loc3", size: 1, npop: 1, npush: 1, fmt: fmt_none_loc},
	op_get_arg0:                {name: "get_arg0", size: 1, npop: 0, npush: 1, fmt: fmt_none_arg},
	op_get_arg1:                {name: "get_arg1", size: 1, npop: 0, npush: 1, fmt: fmt_none_arg},
	op_get_arg2:                {name: "get_arg2", size: 1, npop: 0, npush: 1, fmt: fmt_none_arg},
	op_get_arg3:                {name: "get_arg3", size: 1, npop: 0, npush: 1, fmt: fmt_none_arg},
	op_put_arg0:                {name: "put_arg0", size: 1, npop: 1, npush: 0, fmt: fmt_none_arg},
	op_put_arg1:                {name: "put_arg1", size: 1, npop: 1, npush: 0, fmt: fmt_none_arg},
	op_put_arg2:                {name: "put_arg2", size: 1, npop: 1, npush: 0, fmt: fmt_none_arg},
	op_put_arg3:                {name: "put_arg3", size: 1, npop: 1, npush: 0, fmt: fmt_none_arg},
	op_set_arg0:                {name: "set_arg0", size: 1, npop: 1, npush: 1, fmt: fmt_none_arg},
	op_set_arg1:                {name: "set_arg1", size: 1, npop: 1, npush: 1, fmt: fmt_none_arg},
	op_set_arg2:                {name: "set_arg2", size: 1, npop: 1, npush: 1, fmt: fmt_none_arg},
	op_set_arg3:                {name: "set_arg3", size: 1, npop: 1, npush: 1, fmt: fmt_none_arg},
	op_get_var_ref0:            {name: "get_var_ref0", size: 1, npop: 0, npush: 1, fmt: fmt_none_var_ref},
	op_get_var_ref1:            {name: "get_var_ref1", size: 1, npop: 0, npush: 1, fmt: fmt_none_var_ref},
	op_get_var_ref2:            {name: "get_var_ref2", size: 1, npop: 0, npush: 1, fmt: fmt_none_var_ref},
	op_get_var_ref3:            {name: "get_var_ref3", size: 1, npop: 0, npush: 1, fmt: fmt_none_var_ref},
	op_put_var_ref0:            {name: "put_var_ref0", size: 1, npop: 1, npush: 0, fmt: fmt_none_var_ref},
	op_put_var_ref1:            {name: "put_var_ref1", size: 1, npop: 1, npush: 0, fmt: fmt_none_var_ref},
	op_put_var_ref2:            {name: "put_var_ref2", size: 1, npop: 1, npush: 0, fmt: fmt_none_var_ref},
	op_put_var_ref3:            {name: "put_var_ref3", size: 1, npop: 1, npush: 0, fmt: fmt_none_var_ref},
	op_set_var_ref0:            {name: "set_var_ref0", size: 1, npop: 1, npush: 1, fmt: fmt_none_var_ref},
	op_set_var_ref1:            {name: "set_var_ref1", size: 1, npop: 1, npush: 1, fmt: fmt_none_var_ref},
	op_set_var_ref2:            {name: "set_var_ref2", size: 1, npop: 1, npush: 1, fmt: fmt_none_var_ref},
	op_set_var_ref3:            {name: "set_var_ref3", size: 1, npop: 1, npush: 1, fmt: fmt_none_var_ref},
	op_get_length:              {name: "get_length", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_if_false8:               {name: "if_false8", size: 2, npop: 1, npush: 0, fmt: fmt_label8},
	op_if_true8:                {name: "if_true8", size: 2, npop: 1, npush: 0, fmt: fmt_label8},
	op_goto8:                   {name: "goto8", size: 2, npop: 0, npush: 0, fmt: fmt_label8},
	op_goto16:                  {name: "goto16", size: 3, npop: 0, npush: 0, fmt: fmt_label16},
	op_call0:                   {name: "call0", size: 1, npop: 1, npush: 1, fmt: fmt_npopx},
	op_call1:                   {name: "call1", size: 1, npop: 1, npush: 1, fmt: fmt_npopx},
	op_call2:                   {name: "call2", size: 1, npop: 1, npush: 1, fmt: fmt_npopx},
	op_call3:                   {name: "call3", size: 1, npop: 1, npush: 1, fmt: fmt_npopx},
	op_is_undefined:            {name: "is_undefined", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_is_null:                 {name: "is_null", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_typeof_is_undefined:     {name: "typeof_is_undefined", size: 1, npop: 1, npush: 1, fmt: fmt_none},
	op_typeof_is_function:      {name: "typeof_is_function", size: 1, npop: 1, npush: 1, fmt: fmt_none},
}

const jsAtomEnd = 241

// builtinAtoms maps QuickJS predefined atom IDs (1..jsAtomEnd-1) to their names.
var builtinAtoms = [jsAtomEnd]string{
	1:   "null",
	2:   "false",
	3:   "true",
	4:   "if",
	5:   "else",
	6:   "return",
	7:   "var",
	8:   "this",
	9:   "delete",
	10:  "void",
	11:  "typeof",
	12:  "new",
	13:  "in",
	14:  "instanceof",
	15:  "do",
	16:  "while",
	17:  "for",
	18:  "break",
	19:  "continue",
	20:  "switch",
	21:  "case",
	22:  "default",
	23:  "throw",
	24:  "try",
	25:  "catch",
	26:  "finally",
	27:  "function",
	28:  "debugger",
	29:  "with",
	30:  "class",
	31:  "const",
	32:  "enum",
	33:  "export",
	34:  "extends",
	35:  "import",
	36:  "super",
	37:  "using",
	38:  "implements",
	39:  "interface",
	40:  "let",
	41:  "package",
	42:  "private",
	43:  "protected",
	44:  "public",
	45:  "static",
	46:  "yield",
	47:  "await",
	48:  "",
	49:  "keys",
	50:  "size",
	51:  "length",
	52:  "message",
	53:  "cause",
	54:  "errors",
	55:  "error",
	56:  "suppressed",
	57:  "stack",
	58:  "name",
	59:  "toString",
	60:  "toLocaleString",
	61:  "valueOf",
	62:  "eval",
	63:  "prototype",
	64:  "constructor",
	65:  "configurable",
	66:  "writable",
	67:  "enumerable",
	68:  "value",
	69:  "get",
	70:  "set",
	71:  "of",
	72:  "__proto__",
	73:  "undefined",
	74:  "number",
	75:  "boolean",
	76:  "string",
	77:  "object",
	78:  "symbol",
	79:  "integer",
	80:  "unknown",
	81:  "arguments",
	82:  "callee",
	83:  "caller",
	84:  "<eval>",
	85:  "<ret>",
	86:  "<var>",
	87:  "<arg_var>",
	88:  "<with>",
	89:  "<using_dispose>",
	90:  "use",
	91:  "dispose",
	92:  "disposeAsync",
	93:  "lastIndex",
	94:  "target",
	95:  "index",
	96:  "input",
	97:  "defineProperties",
	98:  "apply",
	99:  "join",
	100: "split",
	101: "construct",
	102: "getPrototypeOf",
	103: "setPrototypeOf",
	104: "isExtensible",
	105: "preventExtensions",
	106: "has",
	107: "deleteProperty",
	108: "defineProperty",
	109: "getOwnPropertyDescriptor",
	110: "ownKeys",
	111: "add",
	112: "done",
	113: "next",
	114: "values",
	115: "source",
	116: "flags",
	117: "global",
	118: "unicode",
	119: "raw",
	120: "rawJSON",
	121: "new.target",
	122: "this.active_func",
	123: "<home_object>",
	124: "<computed_field>",
	125: "<static_computed_field>",
	126: "<class_fields_init>",
	127: "<brand>",
	128: "#constructor",
	129: "as",
	130: "from",
	131: "fromAsync",
	132: "meta",
	133: "*default*",
	134: "*",
	135: "Module",
	136: "then",
	137: "resolve",
	138: "reject",
	139: "promise",
	140: "proxy",
	141: "revoke",
	142: "async",
	143: "exec",
	144: "groups",
	145: "indices",
	146: "status",
	147: "reason",
	148: "globalThis",
	149: "bigint",
	150: "not-equal",
	151: "timed-out",
	152: "ok",
	153: "toJSON",
	154: "maxByteLength",
	155: "zip",
	156: "zipKeyed",
	157: "Object",
	158: "Array",
	159: "Error",
	160: "Number",
	161: "String",
	162: "Boolean",
	163: "Symbol",
	164: "Arguments",
	165: "Math",
	166: "JSON",
	167: "Date",
	168: "Function",
	169: "GeneratorFunction",
	170: "ForInIterator",
	171: "RegExp",
	172: "ArrayBuffer",
	173: "SharedArrayBuffer",
	174: "Uint8ClampedArray",
	175: "Int8Array",
	176: "Uint8Array",
	177: "Int16Array",
	178: "Uint16Array",
	179: "Int32Array",
	180: "Uint32Array",
	181: "BigInt64Array",
	182: "BigUint64Array",
	183: "Float16Array",
	184: "Float32Array",
	185: "Float64Array",
	186: "DataView",
	187: "BigInt",
	188: "WeakRef",
	189: "FinalizationRegistry",
	190: "Map",
	191: "Set",
	192: "WeakMap",
	193: "WeakSet",
	194: "Iterator",
	195: "Iterator Concat",
	196: "Iterator Helper",
	197: "Iterator Wrap",
	198: "Map Iterator",
	199: "Set Iterator",
	200: "Array Iterator",
	201: "String Iterator",
	202: "RegExp String Iterator",
	203: "Generator",
	204: "Proxy",
	205: "Promise",
	206: "PromiseResolveFunction",
	207: "PromiseRejectFunction",
	208: "AsyncFunction",
	209: "AsyncFunctionResolve",
	210: "AsyncFunctionReject",
	211: "AsyncGeneratorFunction",
	212: "AsyncGenerator",
	213: "EvalError",
	214: "RangeError",
	215: "ReferenceError",
	216: "SyntaxError",
	217: "TypeError",
	218: "URIError",
	219: "InternalError",
	220: "DOMException",
	221: "CallSite",
	222: "DisposableStack",
	223: "AsyncDisposableStack",
	224: "SuppressedError",
	225: "<brand>",
	226: "Symbol.toPrimitive",
	227: "Symbol.iterator",
	228: "Symbol.match",
	229: "Symbol.matchAll",
	230: "Symbol.replace",
	231: "Symbol.search",
	232: "Symbol.split",
	233: "Symbol.toStringTag",
	234: "Symbol.isConcatSpreadable",
	235: "Symbol.hasInstance",
	236: "Symbol.species",
	237: "Symbol.unscopables",
	238: "Symbol.asyncIterator",
	239: "Symbol.dispose",
	240: "Symbol.asyncDispose",
}
