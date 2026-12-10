mod common;

use corndogs::client::Transport as _;
use corndogs::transport::Transport;
use std::net::{TcpListener, TcpStream};
use std::thread;
use std::time::Duration;

const SERVICE: &str = "CorndogsService";

fn listener() -> TcpListener {
    TcpListener::bind("127.0.0.1:0").unwrap()
}

fn request(stream: &mut TcpStream) -> Vec<u8> {
    stream.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
    common::read_frame(stream).unwrap().unwrap()
}

fn connect(seeds: String) -> Transport {
    Transport::connect_with(seeds, Duration::from_secs(1), Some(Duration::from_secs(2))).unwrap()
}

#[test]
fn follows_follower_redirect_and_keeps_leader_connection() {
    for status in [6, 7] {
        let follower = listener();
        let leader = listener();
        let client = connect(follower.local_addr().unwrap().to_string());
        let msg = format!("not-leader leader=tcp://{}", leader.local_addr().unwrap());
        let peer = thread::spawn(move || {
            let (mut first, _) = follower.accept().unwrap();
            let original = request(&mut first);
            let id = common::parse_request(&original).id;
            common::write_frame(&mut first, &common::status_reply(id, status, &msg)).unwrap();

            let (mut cached, _) = leader.accept().unwrap();
            assert_eq!(request(&mut cached), original);
            common::write_frame(&mut cached, &common::reply(id, Some(b"swept"))).unwrap();
            let next = common::parse_request(&request(&mut cached));
            common::write_frame(&mut cached, &common::reply(next.id, Some(b"next"))).unwrap();
        });
        assert_eq!(client.call(SERVICE, "CleanUpTimedOut", b"sweep").unwrap(), b"swept");
        assert_eq!(client.call(SERVICE, "SubmitTask", b"submit").unwrap(), b"next");
        peer.join().unwrap();
    }
}

#[test]
fn retries_identical_guarded_request_after_lost_reply() {
    let first = listener();
    let second = listener();
    // Port zero cannot accept a connection. Construction must try the next seed.
    let client = connect(format!(
        "127.0.0.1:0,{},{}",
        first.local_addr().unwrap(),
        second.local_addr().unwrap()
    ));
    let peer = thread::spawn(move || {
        let (mut stream, _) = first.accept().unwrap();
        let original = request(&mut stream);
        drop(stream);
        let (mut stream, _) = second.accept().unwrap();
        assert_eq!(request(&mut stream), original);
        let id = common::parse_request(&original).id;
        common::write_frame(&mut stream, &common::reply(id, Some(b"receipt"))).unwrap();
    });
    assert_eq!(
        client.call(SERVICE, "ClaimGuardedTask", b"operation-id").unwrap(),
        b"receipt"
    );
    peer.join().unwrap();
}

#[test]
fn uncertain_legacy_write_is_not_sent_to_second_seed() {
    let first = listener();
    let second = listener();
    let client = connect(format!(
        "{},{}",
        first.local_addr().unwrap(),
        second.local_addr().unwrap()
    ));
    let peer = thread::spawn(move || {
        let (mut stream, _) = first.accept().unwrap();
        let _ = request(&mut stream);
        drop(stream);
        let (mut stream, _) = second.accept().unwrap();
        let req = common::parse_request(&request(&mut stream));
        assert_eq!(req.op, "GetQueues");
        common::write_frame(&mut stream, &common::reply(req.id, Some(b"queues"))).unwrap();
    });
    let err = client.call(SERVICE, "SubmitTask", b"legacy").unwrap_err();
    assert!(err.to_string().contains("outcome uncertain"));
    assert_eq!(client.call(SERVICE, "GetQueues", b"read").unwrap(), b"queues");
    peer.join().unwrap();
}
