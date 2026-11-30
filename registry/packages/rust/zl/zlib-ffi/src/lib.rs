use std::ffi::CStr;
use std::os::raw::{c_char, c_uchar, c_uint, c_ulong};

extern "C" {
    fn zlibVersion() -> *const c_char;
    fn crc32(crc: c_ulong, buf: *const c_uchar, len: c_uint) -> c_ulong;
}

pub fn version() -> String {
    unsafe {
        let ptr = zlibVersion();
        CStr::from_ptr(ptr).to_string_lossy().into_owned()
    }
}

pub fn crc32_bytes(data: &[u8]) -> u32 {
    unsafe { crc32(0, data.as_ptr(), data.len() as c_uint) as u32 }
}
