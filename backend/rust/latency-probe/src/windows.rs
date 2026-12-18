//! Native Windows measurement: no command spawning or locale-dependent text.
use std::io;
use std::net::Ipv4Addr;
use std::os::windows::io::AsRawSocket;
use std::ptr::{null, null_mut};

use windows_sys::Win32::Foundation::{HANDLE, INVALID_HANDLE_VALUE};
use windows_sys::Win32::NetworkManagement::IpHelper::{
    IcmpCloseHandle, IcmpCreateFile, IcmpSendEcho2Ex,
};
use windows_sys::Win32::Networking::WinSock::{
    setsockopt, WSAGetLastError, IPPROTO_IP, IP_UNICAST_IF,
};

pub(super) fn bind_interface(socket: &socket2::Socket, index: u32) -> io::Result<()> {
    // Winsock expects the interface index in network byte order.
    let encoded = index.to_be_bytes();
    // SAFETY: the socket is borrowed and the byte buffer remains valid for the call.
    let status = unsafe {
        setsockopt(
            socket.as_raw_socket() as usize,
            IPPROTO_IP,
            IP_UNICAST_IF,
            encoded.as_ptr(),
            encoded.len() as i32,
        )
    };
    if status != 0 {
        return Err(io::Error::from_raw_os_error(unsafe { WSAGetLastError() }));
    }
    Ok(())
}

struct EchoHandle(HANDLE);

impl Drop for EchoHandle {
    fn drop(&mut self) {
        // SAFETY: this handle was allocated by IcmpCreateFile and is owned here.
        unsafe { IcmpCloseHandle(self.0) };
    }
}

pub(super) fn echo(ip: Ipv4Addr, source: Ipv4Addr, timeout_ms: u64) -> io::Result<Option<f64>> {
    // SAFETY: the raw handle is validated before use and closed by its owner.
    let handle = unsafe { IcmpCreateFile() };
    if handle.is_null() || handle == INVALID_HANDLE_VALUE {
        return Err(io::Error::last_os_error());
    }
    let handle = EchoHandle(handle);
    let request = b"ip-list-physical-icmp";
    // Echo reply storage includes pointer-bearing fields; give it native alignment.
    let mut storage = [0u64; 64];
    let reply_len = std::mem::size_of_val(&storage);
    // SAFETY: in synchronous mode (no APC or event), all pointers stay valid
    // through the return. Storage is aligned and larger than the reply + payload.
    let count = unsafe {
        IcmpSendEcho2Ex(
            handle.0,
            null_mut(),
            None,
            null(),
            u32::from_ne_bytes(source.octets()),
            u32::from_ne_bytes(ip.octets()),
            request.as_ptr().cast(),
            request.len() as u16,
            null(),
            storage.as_mut_ptr().cast(),
            reply_len as u32,
            timeout_ms.clamp(1, u32::MAX.into()) as u32,
        )
    };
    if count == 0 {
        let error = io::Error::last_os_error();
        return if error
            .raw_os_error()
            .is_some_and(|code| remote_failure(code as u32))
        {
            Ok(None)
        } else {
            Err(error)
        };
    }
    // SAFETY: buffer has been initialized and still lives for the complete read.
    let reply = unsafe { std::slice::from_raw_parts(storage.as_ptr().cast::<u8>(), reply_len) };
    decode_reply(reply, ip)
}

fn remote_failure(code: u32) -> bool {
    matches!(
        code,
        11002 | 11003 | 11004 | 11005 | 11009 | 11010 | 11013 | 11014 | 11040 | 11041
    )
}

fn decode_reply(reply: &[u8], ip: Ipv4Addr) -> io::Result<Option<f64>> {
    // First fields of both ICMP_ECHO_REPLY layouts: address, status and RTT.
    let bytes = reply.get(..12).ok_or(io::ErrorKind::InvalidData)?;
    let status = u32::from_le_bytes(bytes[4..8].try_into().unwrap());
    if status != 0 {
        return if remote_failure(status) {
            Ok(None)
        } else {
            Err(io::Error::from_raw_os_error(status as i32))
        };
    }
    if bytes[..4] != ip.octets() {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "unexpected ICMP peer",
        ));
    }
    let duration = u32::from_le_bytes(bytes[8..12].try_into().unwrap());
    Ok(Some(f64::from(duration).max(0.01)))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn native_echo_and_error_classification() {
        assert!(echo(Ipv4Addr::LOCALHOST, Ipv4Addr::LOCALHOST, 1000)
            .unwrap()
            .is_some());
        let target: Ipv4Addr = "127.0.0.2".parse().unwrap();
        let mut reply = [0u8; 12];
        reply[..4].copy_from_slice(&target.octets());
        assert_eq!(decode_reply(&reply, target).unwrap(), Some(0.01));
        assert!(decode_reply(&reply, Ipv4Addr::LOCALHOST).is_err());
        reply[4..8].copy_from_slice(&11010u32.to_le_bytes());
        assert_eq!(decode_reply(&reply, target).unwrap(), None);
        reply[4..8].copy_from_slice(&11006u32.to_le_bytes());
        assert!(decode_reply(&reply, target).is_err());
    }
}
