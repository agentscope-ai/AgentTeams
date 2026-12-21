#!/usr/bin/env ruby
# frozen_string_literal: true

# Build the QwenPaw-installable plugin zip for a plugin manifest.
#
# Usage:
#   OUT_DIR=dist/adapters/qwenpaw ruby plugins/scripts/build-qwenpaw-adapter.rb plugins/teamharness/plugin.yaml
#
# Resolves an in-tree adapters/qwenpaw build first, then the pinned qwenpaw
# adapter checkout (see plugins/scripts/qwenpaw_adapter.rb), and fails when the
# expected adapter is missing or stale.
require "pathname"
require "yaml"

require_relative "qwenpaw_adapter"

manifest_path = Pathname.new(ARGV[0] || "plugins/teamharness/plugin.yaml").expand_path
plugin_root = manifest_path.dirname
repo_root = plugin_root.ascend.find { |path| (path / ".git").exist? } || plugin_root
manifest = YAML.load_file(manifest_path)
plugin_name = manifest.fetch("metadata").fetch("name")
out_dir = Pathname.new(ENV["OUT_DIR"] || (repo_root / "dist/adapters/qwenpaw").to_s).expand_path

result = QwenPawAdapter.build(
  repo_root: repo_root,
  plugin_root: plugin_root,
  plugin_name: plugin_name,
  manifest_path: manifest_path.to_s,
  out_dir: out_dir
)
abort("no QwenPaw adapter source for plugin #{plugin_name}") if result.nil?

result[:artifacts].each { |path| puts path }
