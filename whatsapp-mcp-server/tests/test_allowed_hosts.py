from types import SimpleNamespace

import main


def _settings(allowed_hosts=None, allowed_origins=None, enabled=True):
    security = (
        SimpleNamespace(allowed_hosts=list(allowed_hosts or []), allowed_origins=list(allowed_origins or []))
        if enabled
        else None
    )
    return SimpleNamespace(transport_security=security)


def test_extend_allowed_hosts_appends_trimmed_values():
    settings = _settings(["127.0.0.1:*", "localhost:*"])

    added = main.extend_allowed_hosts(settings, " whatsapp_mcp:8081, mcp.example.com ,")

    assert added == ["whatsapp_mcp:8081", "mcp.example.com"]
    assert settings.transport_security.allowed_hosts == [
        "127.0.0.1:*",
        "localhost:*",
        "whatsapp_mcp:8081",
        "mcp.example.com",
    ]


def test_extend_allowed_hosts_adds_matching_origins():
    settings = _settings(["localhost:*"], ["http://localhost:*"])

    main.extend_allowed_hosts(settings, "whatsapp_mcp:8081,mcp.example.com,mcp.lan:*")

    assert settings.transport_security.allowed_origins == [
        "http://localhost:*",
        "http://whatsapp_mcp:8081",
        "https://whatsapp_mcp:8081",
        "http://mcp.example.com",
        "https://mcp.example.com",
        "http://mcp.lan:*",
        "https://mcp.lan:*",
    ]


def test_extend_allowed_hosts_empty_value_is_noop():
    settings = _settings(["127.0.0.1:*"], ["http://127.0.0.1:*"])

    assert main.extend_allowed_hosts(settings, " , ") == []
    assert settings.transport_security.allowed_hosts == ["127.0.0.1:*"]
    assert settings.transport_security.allowed_origins == ["http://127.0.0.1:*"]


def test_extend_allowed_hosts_without_transport_security_is_noop():
    settings = _settings(enabled=False)

    assert main.extend_allowed_hosts(settings, "whatsapp_mcp:8081") == []
    assert settings.transport_security is None


def test_default_fastmcp_settings_accept_extension():
    """The module-level FastMCP instance has a mutable Host allowlist."""
    security = main.mcp.settings.transport_security
    assert security is not None
    hosts_before = list(security.allowed_hosts)
    origins_before = list(security.allowed_origins)
    try:
        main.extend_allowed_hosts(main.mcp.settings, "whatsapp_mcp:8081")
        assert "whatsapp_mcp:8081" in security.allowed_hosts
        assert "http://whatsapp_mcp:8081" in security.allowed_origins
    finally:
        security.allowed_hosts[:] = hosts_before
        security.allowed_origins[:] = origins_before


def test_allowed_host_and_origin_pass_sdk_validation():
    """End to end against the SDK's middleware: allowed names pass, others don't."""
    from mcp.server.transport_security import TransportSecurityMiddleware, TransportSecuritySettings

    settings = SimpleNamespace(
        transport_security=TransportSecuritySettings(
            enable_dns_rebinding_protection=True,
            allowed_hosts=["localhost:*"],
            allowed_origins=["http://localhost:*"],
        )
    )
    main.extend_allowed_hosts(settings, "whatsapp_mcp:8081,mcp.lan:*")
    middleware = TransportSecurityMiddleware(settings.transport_security)

    assert middleware._validate_host("whatsapp_mcp:8081")
    assert middleware._validate_host("mcp.lan:9000")
    assert not middleware._validate_host("evil.example:8081")
    assert middleware._validate_origin("http://whatsapp_mcp:8081")
    assert middleware._validate_origin("https://mcp.lan:443")
    assert not middleware._validate_origin("http://evil.example")
