#!/usr/bin/env ruby
# frozen_string_literal: true

require "digest"
require "fileutils"
require "json"
require "open3"
require "pathname"
require "rbconfig"
require "tmpdir"
require "yaml"

# Package one AgentTeamPlugin manifest as a runtime-neutral tar.gz. When
# native packaging is explicitly requested, call the selected Harness
# checkout's optional `make package-plugin` entry and collect the artifacts it
# declares in native-artifacts.json. Core never inspects adapter paths, ZIP
# layouts or native CLI flags.
usage = "Usage: package-plugin.rb [--native] [--harness NAME] [--harness-dir DIR] [MANIFEST]"
args = ARGV.dup
native_requested = false
harness_override = nil
harness_dir_override = nil
manifest_arg = nil
until args.empty?
  arg = args.shift
  case arg
  when "--native"
    native_requested = true
  when "--harness"
    harness_override = args.shift or abort("--harness requires a value")
  when "--harness-dir"
    harness_dir_override = args.shift or abort("--harness-dir requires a value")
  when "-h", "--help"
    puts usage
    exit 0
  else
    abort("unknown argument: #{arg}\n#{usage}") if arg.start_with?("--")
    abort("unexpected argument: #{arg}\n#{usage}") if manifest_arg
    manifest_arg = arg
  end
end

manifest_path = Pathname.new(manifest_arg || "plugins/teamharness/plugin.yaml").expand_path
plugin_root = manifest_path.dirname
repo_root = plugin_root.ascend.find { |path| (path / ".git").exist? } || plugin_root
out_dir = Pathname.new(ENV["OUT_DIR"] || (repo_root / "dist/plugins").to_s).expand_path

validate = Pathname.new(__dir__).expand_path / "validate-plugin.rb"
system(RbConfig.ruby, validate.to_s, manifest_path.to_s) || abort("plugin validation failed")

manifest = YAML.load_file(manifest_path)
metadata = manifest.fetch("metadata")
name = metadata.fetch("name")
version = metadata["version"].to_s
requires = metadata["requires"] || manifest["requires"] || {}
package = manifest.fetch("package")
native_config = package["native"]
declared_harness = native_config.is_a?(Hash) ? native_config["harness"].to_s.strip : ""

native_requested ||= ENV["NATIVE"] == "1" || !ENV["NATIVE_HARNESS"].to_s.strip.empty?
harness_name = harness_override || ENV["NATIVE_HARNESS"].to_s.strip
harness_name = declared_harness if harness_name.empty?
harness_name = harness_name.to_s.strip

out_dir.mkpath
out_path = out_dir / "#{name}.tar.gz"
FileUtils.rm_f(out_path)

includes = package.fetch("include")

def copy_entry(plugin_root, staging_root, entry)
  src = plugin_root / entry
  abort("package include missing: #{src}") unless src.exist?

  dst = staging_root / entry
  if src.directory?
    FileUtils.mkdir_p(dst)
    entries = Dir.glob((src / "*").to_s, File::FNM_DOTMATCH).reject do |path|
      [".", ".."].include?(File.basename(path))
    end
    FileUtils.cp_r(entries, dst)
  else
    FileUtils.mkdir_p(dst.dirname)
    FileUtils.cp(src, dst)
  end
end

def prune_generated(path)
  Dir.glob((path / "**/*").to_s, File::FNM_DOTMATCH).each do |item|
    base = File.basename(item)
    FileUtils.rm_rf(item) if base == "__pycache__" || base == ".DS_Store" || base.end_with?(".pyc")
  end
end

# Directories (at any depth) and file suffixes excluded from the tar.gz.
ZIP_EXCLUDED_DIRS = %w[__pycache__ tests state].freeze

def zip_excluded?(rel)
  parts = rel.split("/")
  parts.any? { |part| ZIP_EXCLUDED_DIRS.include?(part) } ||
    parts.last.end_with?(".pyc") || parts.last.end_with?(".log")
end

file_count = 0
Dir.mktmpdir("agentteams-plugin-") do |tmp|
  staging = Pathname.new(tmp) / name
  staging.mkpath
  includes.each { |entry| copy_entry(plugin_root, staging, entry) }
  prune_generated(staging)

  file_count = Dir.glob((staging / "**/*").to_s, File::FNM_DOTMATCH).count do |item|
    next false if File.directory?(item)
    rel = Pathname.new(item).relative_path_from(staging).to_s
    !zip_excluded?(rel)
  end

  python = <<~PY
    import os, tarfile
    root = #{staging.to_s.dump}
    out = #{out_path.to_s.dump}
    with tarfile.open(out, "w:gz") as tf:
        for dirpath, dirnames, filenames in os.walk(root):
            dirnames[:] = [d for d in dirnames if d != "__pycache__" and d != ".DS_Store"]
            for filename in sorted(filenames):
                if filename == ".DS_Store" or filename.startswith("._") or filename.endswith(".pyc"):
                    continue
                path = os.path.join(dirpath, filename)
                rel = os.path.relpath(path, root)
                tf.add(path, arcname=rel)
  PY
  stdout, stderr, status = Open3.capture3("python3", "-c", python)
  abort("python tar failed: #{stderr}#{stdout}") unless status.success?
end

artifact_paths = [out_path.to_s]
harness_info = nil

if native_requested
  abort_native = lambda do |message|
    FileUtils.rm_f(out_path)
    abort(message)
  end
  abort_native.call("native packaging requested but no Harness is selected; set package.native.harness in the manifest or pass --harness NAME") if harness_name.empty?
  harness_dir = harness_dir_override || ENV["NATIVE_HARNESS_DIR"].to_s.strip
  harness_dir = (repo_root / harness_name).to_s if harness_dir.empty?
  harness_dir = Pathname.new(harness_dir).expand_path
  abort_native.call("native packaging requested via Harness '#{harness_name}' but checkout is missing: #{harness_dir}") unless harness_dir.directory?
  abort_native.call("native packaging requested via Harness '#{harness_name}' but #{harness_dir}/Makefile is missing") unless (harness_dir / "Makefile").file?
  dry_out, dry_err, dry_status = Open3.capture3("make", "-C", harness_dir.to_s, "-n", "package-plugin")
  unless dry_status.success?
    abort_native.call("Harness '#{harness_name}' at #{harness_dir} does not provide the optional 'package-plugin' entry: #{dry_err}#{dry_out}")
  end

  Dir.mktmpdir("agentteams-native-") do |tmp|
    native_out = Pathname.new(tmp)
    build_env = {
      "PLUGIN_DIR" => plugin_root.to_s,
      "OUT_DIR" => native_out.to_s
    }
    stdout, stderr, status = Open3.capture3(
      build_env,
      "make", "-C", harness_dir.to_s, "package-plugin",
      "PLUGIN_DIR=#{plugin_root}", "OUT_DIR=#{native_out}"
    )
    unless status.success?
      abort_native.call("native packaging via Harness '#{harness_name}' failed: #{stderr}#{stdout}")
    end

    declaration_path = native_out / "native-artifacts.json"
    unless declaration_path.file?
      abort_native.call("Harness '#{harness_name}' did not declare native artifacts (missing native-artifacts.json in OUT_DIR)")
    end
    begin
      declaration = JSON.parse(File.read(declaration_path, encoding: "UTF-8"))
    rescue JSON::ParserError => e
      abort_native.call("Harness '#{harness_name}' wrote invalid native-artifacts.json: #{e.message}")
    end
    abort_native.call("Harness '#{harness_name}' native-artifacts.json has unsupported schemaVersion") unless declaration["schemaVersion"] == 1
    declared_plugin = declaration["plugin"].is_a?(Hash) ? declaration["plugin"] : {}
    abort_native.call("Harness '#{harness_name}' declared plugin #{declared_plugin["name"]} #{declared_plugin["version"]} but packaging #{name} #{version}") unless declared_plugin["name"] == name && declared_plugin["version"].to_s == version
    declared_harness_info = declaration["harness"].is_a?(Hash) ? declaration["harness"] : {}
    revision = declared_harness_info["revision"].to_s.strip
    abort_native.call("Harness '#{harness_name}' native-artifacts.json has no harness revision") if revision.empty?
    declared_name = declared_harness_info["name"].to_s.strip
    abort_native.call("Harness '#{harness_name}' native-artifacts.json names harness '#{declared_name}'") unless declared_name.empty? || declared_name == harness_name
    declared_artifacts = declaration["artifacts"]
    abort_native.call("Harness '#{harness_name}' declared no native artifacts") unless declared_artifacts.is_a?(Array) && !declared_artifacts.empty?
    seen = {}
    declared_artifacts.each do |artifact|
      unless artifact.is_a?(Hash) && artifact["name"].is_a?(String) && artifact["sha256"].is_a?(String)
        abort_native.call("Harness '#{harness_name}' native-artifacts.json has an invalid artifact entry")
      end
      artifact_name = artifact["name"]
      unless artifact_name == File.basename(artifact_name) && artifact_name != "." && artifact_name != ".."
        abort_native.call("Harness '#{harness_name}' declared unsafe artifact name: #{artifact_name.inspect}")
      end
      abort_native.call("Harness '#{harness_name}' declared duplicate artifact: #{artifact_name}") if seen[artifact_name]
      seen[artifact_name] = true
      source = native_out / artifact_name
      abort_native.call("Harness '#{harness_name}' declared missing artifact: #{artifact_name}") unless source.file?
      actual = Digest::SHA256.file(source).hexdigest
      abort_native.call("Harness '#{harness_name}' artifact #{artifact_name} sha256 mismatch") unless actual == artifact["sha256"]
      target = out_dir / artifact_name
      abort_native.call("Harness '#{harness_name}' artifact would overwrite #{artifact_name}") if target.to_s == out_path.to_s
      FileUtils.cp(source, target)
      artifact_paths << target.to_s
    end
    harness_info = { name: harness_name, revision: revision }
  end
end

commit = begin
  stdout, _stderr, status = Open3.capture3("git", "-C", repo_root.to_s, "rev-parse", "HEAD")
  status.success? ? stdout.strip : ""
rescue StandardError
  ""
end

artifact_paths = artifact_paths.sort.uniq
artifacts = artifact_paths.map do |path|
  { name: File.basename(path), sha256: Digest::SHA256.file(path).hexdigest }
end

File.write(
  out_dir / "sha256sums.txt",
  artifacts.map { |artifact| "#{artifact[:sha256]}  #{artifact[:name]}" }.join("\n") + "\n"
)

release_manifest = {
  name: name,
  version: version,
  commit: commit,
  files: file_count,
  artifacts: artifacts,
  requires: requires
}
release_manifest[:harness] = harness_info if harness_info
File.write(out_dir / "release-manifest.json", "#{JSON.pretty_generate(release_manifest)}\n")

puts out_path
