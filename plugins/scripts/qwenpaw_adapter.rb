# frozen_string_literal: true

require "fileutils"
require "open3"
require "pathname"
require "rbconfig"
require "tmpdir"

# Resolve and build the QwenPaw-installable archive for a TeamHarness plugin.
#
# The TeamHarness core tree is runtime-neutral. The QwenPaw adapter lives in
# the pinned qwenpaw checkout (or in-tree for plugins that still carry their
# own adapter). The image build (Makefile) and the release build
# (package-plugin.rb) both call this resolver so they can never build from
# different adapter sources.
module QwenPawAdapter
  ADAPTER_SCRIPT = "scripts/build-qwenpaw-plugin.rb"
  PINNED = { "teamharness" => "qwenpaw" }.freeze

  module_function

  def build(repo_root:, plugin_root:, plugin_name:, manifest_path:, out_dir:, env: ENV)
    source = resolve(
      repo_root: repo_root,
      plugin_root: plugin_root,
      plugin_name: plugin_name,
      env: env
    )
    return nil if source.nil?

    out_dir.mkpath
    Dir.mktmpdir("qwenpaw-adapter-") do |tmp|
      build_env = {
        "OUT_DIR" => tmp,
        "PYTHONPYCACHEPREFIX" => File.join(tmp, "pycache")
      }
      stdout, stderr, status = Open3.capture3(
        build_env,
        RbConfig.ruby,
        source[:script].to_s,
        manifest_path.to_s
      )
      abort("qwenpaw adapter build failed: #{stderr}#{stdout}") unless status.success?

      archives = Dir.glob(File.join(tmp, "*.zip")).sort
      abort("qwenpaw adapter build produced no ZIP") if archives.empty?

      artifacts = archives.map do |path|
        target = out_dir / File.basename(path)
        FileUtils.cp(path, target)
        target.to_s
      end
      return {
        artifacts: artifacts,
        adapter_commit: source[:commit],
        adapter_source: source[:source]
      }
    end
  end

  def resolve(repo_root:, plugin_root:, plugin_name:, env: ENV)
    in_tree = plugin_root / "adapters/qwenpaw" / ADAPTER_SCRIPT
    return { script: in_tree, commit: nil, source: "in-tree" } if in_tree.file?

    submodule = PINNED[plugin_name]
    return nil if submodule.nil?

    override = env["QWENPAW_ADAPTER_DIR"].to_s
    unless override.empty?
      dir = Pathname.new(override).expand_path
      script = dir / ADAPTER_SCRIPT
      abort("QWENPAW_ADAPTER_DIR is set but #{script} is missing") unless script.file?
      return { script: script, commit: git_commit(dir), source: "env" }
    end

    submodule_dir = repo_root / submodule
    unless submodule_dir.directory?
      abort(
        "QwenPaw adapter checkout is missing at #{submodule_dir}; " \
        "run: git submodule update --init -- #{submodule}"
      )
    end
    pinned = gitlink_commit(repo_root, submodule)
    abort("repository does not pin #{submodule} as a submodule") if pinned.nil?
    actual = git_commit(submodule_dir)
    if actual.nil? || actual != pinned
      abort(
        "QwenPaw adapter checkout is stale: #{submodule} is at #{actual || "unknown"}, " \
        "repository pins #{pinned}; run: git submodule update --init -- #{submodule}"
      )
    end
    script = submodule_dir / "adapters/teamharness" / ADAPTER_SCRIPT
    abort("pinned QwenPaw adapter build script is missing: #{script}") unless script.file?
    { script: script, commit: actual, source: "pinned:#{submodule}" }
  end

  def gitlink_commit(repo_root, submodule)
    stdout, _stderr, status = Open3.capture3(
      "git", "-C", repo_root.to_s, "ls-tree", "HEAD", "--", submodule
    )
    return nil unless status.success?

    line = stdout.lines.find { |entry| entry.include?("\t#{submodule}") }
    match = line&.match(/\A160000 commit ([0-9a-f]{40})\t/)
    match && match[1]
  end

  def git_commit(path)
    stdout, _stderr, status = Open3.capture3("git", "-C", path.to_s, "rev-parse", "HEAD")
    status.success? ? stdout.strip : nil
  end
end
