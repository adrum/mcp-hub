//! WebSocket plumbing for the hub socket: reading an HTTP request head (so
//! one socket can serve plain HTTP and WebSocket upgrades), the server-side
//! upgrade, a client connect, and a pump that owns a connection on one
//! thread while other threads send through a channel. From Porthole.

use std::io::{self, Read, Write};
use std::os::unix::net::UnixStream;
use std::path::Path;
use std::sync::mpsc::{Receiver, TryRecvError};
use std::time::{Duration, Instant};

use tungstenite::protocol::Role;
use tungstenite::{Message, WebSocket};

/// The start of an HTTP/1.1 request.
#[derive(Debug, Default)]
pub struct Head {
    pub method: String,
    pub path: String,
    pub headers: Vec<(String, String)>,
}

impl Head {
    pub fn header(&self, name: &str) -> Option<&str> {
        self.headers
            .iter()
            .find(|(k, _)| k.eq_ignore_ascii_case(name))
            .map(|(_, v)| v.as_str())
    }

    pub fn is_upgrade(&self) -> bool {
        self.header("upgrade")
            .is_some_and(|v| v.eq_ignore_ascii_case("websocket"))
    }
}

/// Read a request head byte by byte (so nothing past it is consumed).
pub fn read_head(stream: &mut impl Read) -> io::Result<Head> {
    let mut buf = Vec::with_capacity(512);
    let mut byte = [0u8; 1];
    while !buf.ends_with(b"\r\n\r\n") {
        if buf.len() > 16 * 1024 {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "request head too large",
            ));
        }
        if stream.read(&mut byte)? == 0 {
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "closed before the request head",
            ));
        }
        buf.push(byte[0]);
    }
    let text = String::from_utf8_lossy(&buf);
    let mut lines = text.split("\r\n");
    let mut first = lines.next().unwrap_or_default().split_whitespace();
    let method = first.next().unwrap_or_default().to_string();
    let path = first.next().unwrap_or_default().to_string();
    let headers = lines
        .filter_map(|l| l.split_once(':'))
        .map(|(k, v)| (k.trim().to_string(), v.trim().to_string()))
        .collect();
    Ok(Head {
        method,
        path,
        headers,
    })
}

/// Answer a plain HTTP request and close.
pub fn respond(mut stream: impl Write, status: u16, body: &[u8], content_type: &str) {
    let reason = match status {
        200 => "OK",
        400 => "Bad Request",
        404 => "Not Found",
        _ => "Error",
    };
    let head = format!(
        "HTTP/1.1 {status} {reason}\r\nContent-Type: {content_type}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        body.len()
    );
    let _ = stream.write_all(head.as_bytes());
    let _ = stream.write_all(body);
}

/// Finish a WebSocket upgrade whose head was already read.
pub fn accept<S: Read + Write>(mut stream: S, head: &Head) -> io::Result<WebSocket<S>> {
    let key = head
        .header("sec-websocket-key")
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "missing Sec-WebSocket-Key"))?;
    let accept = tungstenite::handshake::derive_accept_key(key.as_bytes());
    let response = format!(
        "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: {accept}\r\n\r\n"
    );
    stream.write_all(response.as_bytes())?;
    Ok(WebSocket::from_raw_socket(stream, Role::Server, None))
}

/// Connect to a Unix socket and upgrade `path` to a WebSocket.
pub fn connect(socket: &Path, path: &str) -> io::Result<WebSocket<UnixStream>> {
    let stream = UnixStream::connect(socket)?;
    stream.set_read_timeout(Some(Duration::from_secs(10)))?;
    let url = format!("ws://localhost{path}");
    let (ws, _) = tungstenite::client::client(url.as_str(), stream)
        .map_err(|e| io::Error::other(format!("WebSocket upgrade failed: {e}")))?;
    Ok(ws)
}

fn is_timeout(e: &tungstenite::Error) -> bool {
    matches!(e, tungstenite::Error::Io(io) if matches!(io.kind(), io::ErrorKind::WouldBlock | io::ErrorKind::TimedOut))
}

/// Own a WebSocket on the calling thread: send what arrives on `outgoing`,
/// hand received text to `on_text`, ping every `ping_every` and give up
/// after `max_silence` with nothing received. Returns why it stopped.
pub fn pump(
    mut ws: WebSocket<UnixStream>,
    outgoing: &Receiver<String>,
    mut on_text: impl FnMut(String),
    ping_every: Option<Duration>,
    max_silence: Option<Duration>,
) -> String {
    let _ = ws
        .get_mut()
        .set_read_timeout(Some(Duration::from_millis(20)));
    let mut last_ping = Instant::now();
    let mut last_heard = Instant::now();
    loop {
        loop {
            match outgoing.try_recv() {
                Ok(text) => {
                    if let Err(e) = ws.send(Message::text(text)) {
                        return format!("send failed: {e}");
                    }
                }
                Err(TryRecvError::Empty) => break,
                Err(TryRecvError::Disconnected) => {
                    let _ = ws.close(None);
                    let _ = ws.flush();
                    return "closed locally".into();
                }
            }
        }
        if let Some(every) = ping_every
            && last_ping.elapsed() >= every
        {
            last_ping = Instant::now();
            if let Err(e) = ws.send(Message::Ping(Vec::new().into())) {
                return format!("ping failed: {e}");
            }
        }
        if let Some(max) = max_silence
            && last_heard.elapsed() > max
        {
            return format!("no reply for {} s", max.as_secs());
        }
        match ws.read() {
            Ok(Message::Text(t)) => {
                last_heard = Instant::now();
                on_text(t.as_str().to_string());
            }
            Ok(Message::Close(_)) => return "closed by peer".into(),
            Ok(_) => last_heard = Instant::now(),
            Err(e) if is_timeout(&e) => {}
            Err(tungstenite::Error::ConnectionClosed) | Err(tungstenite::Error::AlreadyClosed) => {
                return "closed".into();
            }
            Err(e) => return format!("{e}"),
        }
    }
}
