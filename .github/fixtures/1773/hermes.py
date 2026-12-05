from tools.terminal_tool import terminal_tool
result = terminal_tool("agt get workers -o json >/dev/null && printf 'agt-pass-%s' 1773", timeout=25)
assert 'agt-pass-1773' in str(result), str(result)[:400]
