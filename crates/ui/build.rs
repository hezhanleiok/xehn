fn main() {
    println!("cargo:rerun-if-changed=ui");
    println!("cargo:rerun-if-changed=../../assets/xehn-64.png");
    slint_build::compile("ui/app.slint").expect("compile ui/app.slint");
}
