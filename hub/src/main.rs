use mcp_hub::cli;

fn main() {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let result = match args.first().map(String::as_str) {
        None => mcp_hub::proxy::run().map_err(|e| e.to_string()),
        Some("daemon") => cli::daemon(&args[1..]),
        Some("status") => cli::status(),
        Some("servers") => cli::servers(&args[1..]),
        Some("import") => cli::import(&args[1..]),
        Some("install") => cli::install(),
        Some("uninstall") => cli::uninstall(),
        Some("--version" | "-V") => {
            println!("mcp-hub {}", mcp_hub::VERSION);
            Ok(())
        }
        Some("--help" | "-h" | "help") => {
            println!("{}", cli::USAGE);
            Ok(())
        }
        Some(other) => Err(format!("unknown command {other:?}\n{}", cli::USAGE)),
    };
    if let Err(e) = result {
        eprintln!("mcp-hub: {e}");
        std::process::exit(1);
    }
}
