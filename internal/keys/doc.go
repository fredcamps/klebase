// Package keys builds the order-preserving byte keys stored in the tree:
// db_id ‖ store_id ‖ space ‖ enc(user_key) ‖ ^begin_lsn, where enc escapes
// 0x00 so that byte order equals key order and newer versions sort first. An
// unknown space tag returns keys.ErrCorrupt. It imports only the standard
// library.
package keys
