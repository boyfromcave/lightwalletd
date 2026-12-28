// Copyright (c) 2026 The Ycash developers
// Distributed under the MIT software license, see the accompanying
// file LICENSE or https://www.opensource.org/licenses/mit-license.php .

//! What a client may send: border and wrong parameters of every call, and wrong requests.

use std::io::{Read, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::{Arc, Mutex};

use serde_json::{json, Value};
use yugen_hostd::dpf;
use yugen_hostd::host::{Host, PkgItem};
use yugen_hostd::server::{lock, serve};
use yugen_ref::hostidx::mailbox_entry;
use yugen_ref::params::*;
use yugen_ref::tree::canary_nullifier;

const LAST: u32 = 160;

fn host(n: &str) -> Host {
    let d = std::env::temp_dir().join(format!("yugen-hostd-limits-{n}-{}", std::process::id()));
    let _ = std::fs::remove_dir_all(&d);
    let mut h = Host::open("A", d, NET_REGTEST);
    h.activation = Some(112);
    for i in 1..=3u8 {
        let p = json!([hex::encode([i; 32]), hex::encode(vec![i; 1700])]);
        h.call("yh_putrecord", &p).unwrap();
    }
    for b in 112..=LAST + 3 {
        h.apply_block(&json!({"height": b, "hash": format!("{b:064x}"), "transfers": []}))
            .unwrap();
    }
    h
}

/// A mailbox entry for leaf `pos` (0 is the canary).
fn entry(pos: u64, tag: u8) -> String {
    let e = mailbox_entry(&canary_nullifier().1, 1, pos, &[tag; PKG_SHORT_LEN]);
    hex::encode(e)
}

/// Values a caller can put in any place.
fn values() -> Vec<Value> {
    let key = |depth| hex::encode(dpf::gen_random(0, depth).0.encode());
    let h = LAST as u64;
    let mut v: Vec<Value> = [
        0,
        1,
        2,
        3,
        4,
        7,
        15,
        16,
        111,
        112,
        113,
        h - 16,
        h - 1,
        h,
        h + 1,
        h + 3,
        h + 4,
        h + 16,
    ]
    .into_iter()
    .chain([8, 16, 32, 63].map(|b| (1u64 << b) - 1))
    .chain([8, 16, 32, 63].map(|b| 1u64 << b))
    .chain([(1 << 32) + h, (1 << 60) + 1, u64::MAX - 1, u64::MAX])
    .map(|x| json!(x))
    .collect();
    v.extend([
        json!(null),
        json!(true),
        json!(-1),
        json!(1.5),
        json!([]),
        json!({}),
        json!(""),
    ]);
    v.extend([
        json!("0"),
        json!("zz"),
        json!("é"),
        json!([[[]]]),
        json!("00".repeat(32)),
        json!("ff".repeat(32)),
        json!("01".repeat(32)),
    ]);
    v.extend(
        [1, 47, 48, 1700, ADDR_RECORD_MAX, ADDR_RECORD_MAX + 1].map(|n| json!("01".repeat(n))),
    );
    v.extend(
        [
            0,
            1,
            ADDR_TREE_DEPTH - 1,
            ADDR_TREE_DEPTH,
            ADDR_TREE_DEPTH + 1,
            63,
        ]
        .map(|d| json!(key(d))),
    );
    v.extend([0, 1, (1 << 40) - 1].map(|p| json!(entry(p, 9))));
    v
}

const METHODS: [&str; 16] = [
    "yh_gettransparency",
    "yh_getinfo",
    "yh_getsyncroots",
    "yh_getlocators",
    "yh_putrecord",
    "yh_addrquery",
    "yh_getpackages",
    "yh_getpkgcount",
    "yh_getslim",
    "yh_getslimhash",
    "yh_getslots",
    "yh_gettoken",
    "yh_uploadmailbox",
    "yh_fetchmailbox",
    "",
    "no_such_method",
];

#[test]
fn every_call_answers_every_parameter() {
    let mut h = host("table");
    let v = values();
    let few: Vec<&Value> = v.iter().step_by(3).collect();
    let good = h.call("yh_getsyncroots", &json!([])).unwrap();
    let mut n = 0;
    for m in METHODS {
        for p in [
            json!(null),
            json!([]),
            json!({}),
            json!("x"),
            json!(7),
            json!({"0": 1}),
        ] {
            let _ = h.call(m, &p);
        }
        for a in &v {
            let _ = h.call(m, &json!([a]));
            for b in &v {
                let _ = h.call(m, &json!([a, b]));
                n += 1;
                for c in few.iter().filter(|_| {
                    ["yh_getpackages", "yh_fetchmailbox", "yh_uploadmailbox"].contains(&m)
                }) {
                    let _ = h.call(m, &json!([a, b, c]));
                    n += 1;
                }
            }
        }
    }
    assert!(n > 100_000, "{n}");
    // still the host it was
    assert_eq!(h.call("yh_getsyncroots", &json!([])).unwrap(), good);
}

#[test]
fn the_range_of_sync_roots() {
    let mut h = host("since");
    let mut counts = |p: Value| {
        let r = h.call("yh_getsyncroots", &p).unwrap();
        assert_eq!(r["h"], LAST);
        r["counts"].as_array().unwrap().len()
    };
    assert_eq!(counts(json!([])), 4);
    assert_eq!(counts(json!([111])), 4);
    assert_eq!(counts(json!([112])), 3);
    assert_eq!(counts(json!([LAST - 16])), 1);
    for since in [
        LAST as u64,
        LAST as u64 + 1,
        LAST as u64 + 16,
        u32::MAX as u64,
        1 << 32,
        u64::MAX,
    ] {
        assert_eq!(counts(json!([since])), 0, "{since}");
    }
}

fn send(at: &str, raw: &[u8]) -> String {
    let mut s = TcpStream::connect(at).unwrap();
    s.set_read_timeout(Some(std::time::Duration::from_secs(20)))
        .unwrap();
    let _ = s.write_all(raw);
    let _ = s.shutdown(std::net::Shutdown::Write);
    let mut o = Vec::new();
    let _ = s.read_to_end(&mut o);
    String::from_utf8_lossy(&o).into_owned()
}

fn post(at: &str, body: &str) -> String {
    send(
        at,
        format!(
            "POST / HTTP/1.1\r\nContent-Length: {}\r\n\r\n{body}",
            body.len()
        )
        .as_bytes(),
    )
}

#[test]
fn the_server_goes_on() {
    let h = Arc::new(Mutex::new(host("server")));
    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    let at = l.local_addr().unwrap().to_string();
    let h2 = h.clone();
    std::thread::spawn(move || serve(l, h2));
    let info = r#"{"method":"yh_getinfo","params":[],"id":1}"#;
    let ok = |why: &str| assert!(post(&at, info).contains("\"sync_height\":160"), "{why}");
    ok("first");
    let up = r#"{"method":"yh_uploadmailbox","params":[7,"ENTRY"],"id":1}"#
        .replace("ENTRY", &entry(0, 3));
    assert!(
        post(&at, &up).contains("\"accepted\":true"),
        "a long call fits"
    );
    let long = vec![b'a'; 20_000];
    let deep = "[".repeat(100_000);
    let cases: Vec<Vec<u8>> = vec![
        vec![],
        b"\r\n\r\n".to_vec(),
        vec![0xff; 300],
        long.clone(),
        [b"POST / HTTP/1.1\r\nX: ", &long[..], b"\r\n\r\n"].concat(),
        format!(
            "POST / HTTP/1.1\r\nContent-Length: {}\r\n\r\n{{}}",
            u64::MAX
        )
        .into_bytes(),
        b"POST / HTTP/1.1\r\nContent-Length: -1\r\n\r\n".to_vec(),
        b"POST / HTTP/1.1\r\nContent-Length: 100\r\n\r\n{".to_vec(),
        format!(
            "POST / HTTP/1.1\r\nContent-Length: {}\r\n\r\n{deep}",
            deep.len()
        )
        .into_bytes(),
    ];
    for (i, c) in cases.iter().enumerate() {
        send(&at, c);
        ok(&format!("after case {i}"));
    }
    // a call that fails inside: this caller gets an error, the next one its answer
    let roots = r#"{"method":"yh_getsyncroots","params":[],"id":1}"#;
    let before = post(&at, roots);
    let far = PkgItem {
        entry: vec![],
        nf1: [0; 32],
        pos: 5000,
        height: 112,
        txid: String::new(),
    };
    lock(&h).packages.insert((0, 0), vec![far]);
    lock(&h).sizes.insert(112, 10_000);
    let bad = post(
        &at,
        r#"{"method":"yh_getpackages","params":[0,0,112],"id":5}"#,
    );
    assert!(
        bad.contains("internal error") && bad.contains("\"id\":5"),
        "{bad}"
    );
    ok("after a call that failed inside");
    assert_eq!(post(&at, roots), before);
    assert!(!h.is_poisoned());
    // and a lock left by a thread that died in it
    let h3 = h.clone();
    let _ = std::thread::spawn(move || {
        let _g = h3.lock();
        panic!("on purpose");
    })
    .join();
    assert!(h.is_poisoned());
    ok("after a poisoned lock");
    assert_eq!(post(&at, roots), before);
    let new = json!({"method": "yh_putrecord", "params": [hex::encode([7u8; 32]), hex::encode(vec![7u8; 1700])], "id": 1});
    assert!(
        post(&at, &new.to_string()).contains("\"index\":3"),
        "a write still works"
    );
}
