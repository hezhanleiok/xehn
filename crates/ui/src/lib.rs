//! Slint UI for the XEHN Rust shell (Phase 2: shell chrome matching the Go client).

// Slint's generated component code contains `todo!()` stubs for features we do
// not use (Rust-defined components); the workspace denies `clippy::todo`.
#![allow(clippy::todo)]

mod map;
mod theme;

pub use map::{FlagRenderer, MapRenderer, home_map_body_size, map_palette};
pub use theme::{apply_font_scale, apply_language, apply_palette};

slint::include_modules!();
