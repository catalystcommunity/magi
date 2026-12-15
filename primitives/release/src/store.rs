//! Release records in a JSON-lines file. Each line is a full snapshot of one
//! release; the last line for an ID wins. The file is compacted at open.

use std::collections::HashMap;
use std::fs::{File, OpenOptions};
use std::io::{BufRead, BufReader, Write};
use std::path::{Path, PathBuf};
use std::sync::Mutex;

use serde::{Deserialize, Serialize};

use crate::api::{Release, ReleaseItem};
use crate::config::TargetConfig;

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
struct ItemJson {
    target: String,
    image: String,
    previous_image: String,
    status: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    message: Option<String>,
}

/// Stored form of a release. `rollback_of` is local: it names the release
/// that a rollback release restores.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
struct RecordJson {
    id: String,
    owner: String,
    status: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    reason: Option<String>,
    items: Vec<ItemJson>,
    created_ms: u64,
    updated_ms: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    rollback_of: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    applied: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    not_rendered: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    manifests: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    targets: Option<Vec<TargetConfig>>,
}

#[derive(Debug, Clone, PartialEq)]
pub struct Record {
    pub release: Release,
    pub rollback_of: Option<String>,
    /// The render of the released commit, until the release ends.
    pub manifests: Option<String>,
    /// The targets of the render. The release, its restore, and the new
    /// process of a rollout of the controller use them, also after the
    /// ConfigMap release-targets changed.
    pub targets: Option<Vec<TargetConfig>>,
}

impl From<&Record> for RecordJson {
    fn from(r: &Record) -> Self {
        let x = &r.release;
        RecordJson {
            id: x.id.clone(),
            owner: x.owner.clone(),
            status: x.status.clone(),
            reason: x.reason.clone(),
            items: x.items.iter().map(|i| ItemJson {
                target: i.target.clone(),
                image: i.image.clone(),
                previous_image: i.previous_image.clone(),
                status: i.status.clone(),
                message: i.message.clone(),
            }).collect(),
            created_ms: x.created_ms,
            updated_ms: x.updated_ms,
            rollback_of: r.rollback_of.clone(),
            applied: x.applied.clone(),
            not_rendered: x.not_rendered.clone(),
            manifests: r.manifests.clone(),
            targets: r.targets.clone(),
        }
    }
}

impl From<RecordJson> for Record {
    fn from(r: RecordJson) -> Self {
        Record {
            release: Release {
                id: r.id,
                owner: r.owner,
                status: r.status,
                reason: r.reason,
                items: r.items.into_iter().map(|i| ReleaseItem {
                    target: i.target,
                    image: i.image,
                    previous_image: i.previous_image,
                    status: i.status,
                    message: i.message,
                }).collect(),
                created_ms: r.created_ms,
                updated_ms: r.updated_ms,
                applied: r.applied,
                not_rendered: r.not_rendered,
            },
            rollback_of: r.rollback_of,
            manifests: r.manifests,
            targets: r.targets,
        }
    }
}

struct Mem {
    records: HashMap<String, Record>,
    order: Vec<String>,
}

/// Makes the written lines durable. A test gives a slow disk.
type SyncFn = Box<dyn Fn(&File) -> std::io::Result<()> + Send + Sync>;

/// The file and the records in memory have their own locks. A write holds
/// the lock of the file while it waits for the disk; a read takes only the
/// lock of the memory, so a read does not wait for the disk.
pub struct Store {
    path: PathBuf,
    file: Mutex<File>,
    mem: Mutex<Mem>,
    sync: SyncFn,
}

impl Store {
    /// Opens `<dir>/releases.jsonl`, loads it, and rewrites it compacted.
    pub fn open(dir: &Path) -> anyhow::Result<Self> {
        std::fs::create_dir_all(dir)?;
        let path = dir.join("releases.jsonl");
        let mut records = HashMap::new();
        let mut order = Vec::new();
        if let Ok(f) = File::open(&path) {
            for (n, line) in BufReader::new(f).lines().enumerate() {
                let line = line?;
                if line.trim().is_empty() {
                    continue;
                }
                // A torn last line after a crash is skipped; other bad lines stop startup.
                let r: RecordJson = match serde_json::from_str(&line) {
                    Ok(r) => r,
                    Err(e) => {
                        tracing::warn!(line = n + 1, error = %e, "skip unreadable release record");
                        continue;
                    }
                };
                if !records.contains_key(&r.id) {
                    order.push(r.id.clone());
                }
                records.insert(r.id.clone(), Record::from(r));
            }
        }
        let tmp = dir.join("releases.jsonl.tmp");
        {
            let mut f = File::create(&tmp)?;
            for id in &order {
                writeln!(f, "{}", serde_json::to_string(&RecordJson::from(&records[id]))?)?;
            }
            f.sync_all()?;
        }
        std::fs::rename(&tmp, &path)?;
        let file = OpenOptions::new().append(true).open(&path)?;
        Ok(Store { path, file: Mutex::new(file), mem: Mutex::new(Mem { records, order }), sync: Box::new(File::sync_data) })
    }

    /// Replaces the call that makes each write durable, for example with a
    /// slow disk in a test.
    pub fn with_sync(mut self, sync: impl Fn(&File) -> std::io::Result<()> + Send + Sync + 'static) -> Self {
        self.sync = Box::new(sync);
        self
    }

    pub fn path(&self) -> &Path {
        &self.path
    }

    /// Writes a snapshot and updates memory. It waits for the disk: call
    /// it from a thread that can block, not from a task of the runtime.
    pub fn put(&self, r: Record) -> anyhow::Result<()> {
        let line = serde_json::to_string(&RecordJson::from(&r))?;
        // The lock of the file stays until memory has the record, so the
        // order of the writes in memory is the order in the file.
        let mut file = self.file.lock().unwrap();
        let f: &mut File = &mut file;
        writeln!(f, "{line}")?;
        (self.sync)(&*f)?;
        let mut m = self.mem.lock().unwrap();
        if !m.records.contains_key(&r.release.id) {
            m.order.push(r.release.id.clone());
        }
        m.records.insert(r.release.id.clone(), r);
        Ok(())
    }

    pub fn get(&self, id: &str) -> Option<Record> {
        self.mem.lock().unwrap().records.get(id).cloned()
    }

    /// Newest first.
    pub fn list(&self, filter: impl Fn(&Release) -> bool, limit: usize) -> Vec<Release> {
        let m = self.mem.lock().unwrap();
        m.order.iter().rev().map(|id| &m.records[id].release).filter(|r| filter(r)).take(limit).cloned().collect()
    }

    /// Oldest first.
    pub fn all(&self) -> Vec<Record> {
        let m = self.mem.lock().unwrap();
        m.order.iter().map(|id| m.records[id].clone()).collect()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn rec(id: &str, status: &str) -> Record {
        Record {
            release: Release {
                id: id.into(), owner: "user:a".into(), status: status.into(), reason: None,
                items: vec![ReleaseItem { target: "t".into(), image: "i:2".into(), previous_image: "i:1".into(), status: status.into(), message: Some("m".into()) }],
                created_ms: 1, updated_ms: 2, applied: None, not_rendered: None,
            },
            rollback_of: Some("rel_x".into()),
            manifests: None, targets: None,
        }
    }

    #[test]
    fn reopen_keeps_last_snapshot() {
        let d = tempfile::tempdir().unwrap();
        let s = Store::open(d.path()).unwrap();
        s.put(rec("a", "pending")).unwrap();
        s.put(rec("b", "pending")).unwrap();
        s.put(rec("a", "succeeded")).unwrap();
        drop(s);
        std::fs::OpenOptions::new().append(true).open(d.path().join("releases.jsonl")).unwrap().write_all(b"{\"torn").unwrap();
        let s = Store::open(d.path()).unwrap();
        assert_eq!(s.get("a").unwrap(), rec("a", "succeeded"));
        assert_eq!(s.list(|_| true, 10).iter().map(|r| r.id.as_str()).collect::<Vec<_>>(), ["b", "a"]);
        assert_eq!(std::fs::read_to_string(s.path()).unwrap().lines().count(), 2);
    }

    /// A read does not wait while a write waits for the disk.
    #[test]
    fn a_read_does_not_wait_for_the_disk() {
        let d = tempfile::tempdir().unwrap();
        let (entered_tx, entered_rx) = std::sync::mpsc::channel();
        let (release_tx, release_rx) = std::sync::mpsc::channel::<()>();
        let release_rx = Mutex::new(release_rx);
        let s = Store::open(d.path()).unwrap().with_sync(move |f| {
            entered_tx.send(()).unwrap();
            // The disk answers when the test says so.
            release_rx.lock().unwrap().recv().unwrap();
            f.sync_data()
        });
        let s = std::sync::Arc::new(s);
        let w = {
            let s = s.clone();
            std::thread::spawn(move || s.put(rec("a", "pending")).unwrap())
        };
        entered_rx.recv().unwrap();
        // The reads run on their own thread: a read that waits for the
        // write fails the test, and it does not stop it.
        let (read_tx, read_rx) = std::sync::mpsc::channel();
        {
            let s = s.clone();
            std::thread::spawn(move || read_tx.send((s.get("a"), s.list(|_| true, 10).len(), s.all().len())).unwrap());
        }
        let read = read_rx.recv_timeout(std::time::Duration::from_millis(200));
        release_tx.send(()).unwrap();
        w.join().unwrap();
        assert_eq!(read.expect("a read waited for the disk"), (None, 0, 0));
        assert_eq!(s.get("a").unwrap(), rec("a", "pending"));
    }
}
