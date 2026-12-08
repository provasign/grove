use serde_json::from_str;
use std::collections::HashMap;

fn main() {
    let v: i32 = from_str("1").unwrap();
    let s = serde_json::to_string(&v).unwrap();
    let mut m: HashMap<String, String> = HashMap::new();
    m.insert(s.clone(), s);
}
