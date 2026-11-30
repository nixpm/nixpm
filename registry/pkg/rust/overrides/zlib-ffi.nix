# Named override for rust/zlib-ffi:
# Version, src, and hash stay in pkg/rust/zl.json; this override adds ONLY
# the non-standard native C library dependency (`pkgs.zlib` + `-l z`).
{ pkgs, ... }:
base:
base
// {
  nativeDeps = (base.nativeDeps or [ ]) ++ [ pkgs.zlib ];
  config = (base.config or { }) // {
    nativeLibs = [ "z" ];
  };
}
