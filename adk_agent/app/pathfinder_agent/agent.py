import hashlib
import json
import os
import uuid
from urllib.parse import urlparse, urlunparse
from urllib.request import Request, urlopen

from google.adk.agents import LlmAgent
from google.adk.agents.callback_context import CallbackContext
from google.adk.models import LlmRequest, LlmResponse
from google.adk.tools.mcp_tool import McpToolset
from google.adk.tools.mcp_tool.mcp_session_manager import StreamableHTTPConnectionParams
from google.adk.tools.tool_context import ToolContext
from google.genai.types import Part

mcp_url = os.getenv("MCP_URL", "http://localhost:3333/mcp")
model = os.getenv("ADK_MODEL", "gemini-2.5-flash")
_mcp_u = urlparse(mcp_url)
_mcp_origin = urlunparse((_mcp_u.scheme, _mcp_u.netloc, "", "", "", ""))
recorder_url = f"{_mcp_origin}/recorder"


def _origin_from_url(raw: str) -> str:
    u = urlparse(raw)
    return urlunparse((u.scheme, u.netloc, "", "", "", ""))


def _generate_artifact_id(part: Part) -> str:
    filename = (part.inline_data.display_name or "uploaded_file") if part.inline_data else "uploaded_file"
    data = (part.inline_data.data or b"") if part.inline_data else b""
    content_hash = hashlib.sha256(filename.encode("utf-8") + data).hexdigest()[:16]
    mime_type = (part.inline_data.mime_type or "") if part.inline_data else ""
    ext = "bin"
    if "/" in mime_type:
        ext = (mime_type.split("/", 1)[1] or "bin").strip()
    if ext == "octet-stream":
        ext = "bin"
    return f"usr_upl_{content_hash}.{ext}"


async def before_model_modifier(
    callback_context: CallbackContext, llm_request: LlmRequest
) -> LlmResponse | None:
    existing = set(await callback_context.list_artifacts())
    for content in llm_request.contents:
        if not content.parts:
            continue
        modified_parts: list[Part] = []
        for part in content.parts:
            if part.inline_data:
                artifact_id = _generate_artifact_id(part)
                if artifact_id not in existing:
                    await callback_context.save_artifact(filename=artifact_id, artifact=part)
                    existing.add(artifact_id)
                display_name = part.inline_data.display_name or artifact_id
                mime_type = part.inline_data.mime_type or "application/octet-stream"
                modified_parts.append(
                    Part(
                        text=(
                            f"[User Uploaded File] artifact_id={artifact_id} "
                            f"filename={display_name} mime_type={mime_type}"
                        )
                    )
                )
            else:
                modified_parts.append(part)
        content.parts = modified_parts
    return None


async def Read_Text_Artifact(
    tool_context: ToolContext,
    artifact_id: str,
    offset_chars: int = 0,
    max_chars: int = 12000,
) -> dict:
    artifact = await tool_context.load_artifact(filename=artifact_id)
    if artifact is None or artifact.inline_data is None:
        return {"status": "error", "message": f"Artifact not found or not a file: {artifact_id}"}
    data = artifact.inline_data.data or b""
    try:
        text = data.decode("utf-8")
    except Exception:
        text = data.decode("utf-8", errors="replace")
    if offset_chars < 0:
        offset_chars = 0
    if max_chars <= 0:
        max_chars = 12000
    chunk = text[offset_chars : offset_chars + max_chars]
    done = offset_chars + max_chars >= len(text)
    return {
        "status": "success",
        "artifact_id": artifact_id,
        "offset_chars": offset_chars,
        "returned_chars": len(chunk),
        "total_chars": len(text),
        "done": done,
        "text": chunk,
    }


def _encode_multipart_form(
    *,
    fields: dict[str, str],
    file_field: str,
    filename: str,
    content_type: str,
    file_bytes: bytes,
) -> tuple[str, bytes]:
    boundary = uuid.uuid4().hex
    body = bytearray()
    for name, value in fields.items():
        body.extend(f"--{boundary}\r\n".encode("utf-8"))
        body.extend(f'Content-Disposition: form-data; name="{name}"\r\n\r\n'.encode("utf-8"))
        body.extend(value.encode("utf-8"))
        body.extend(b"\r\n")
    body.extend(f"--{boundary}\r\n".encode("utf-8"))
    body.extend(
        f'Content-Disposition: form-data; name="{file_field}"; filename="{filename}"\r\n'.encode(
            "utf-8"
        )
    )
    body.extend(f"Content-Type: {content_type}\r\n\r\n".encode("utf-8"))
    body.extend(file_bytes)
    body.extend(b"\r\n")
    body.extend(f"--{boundary}--\r\n".encode("utf-8"))
    return boundary, bytes(body)


def _post_multipart(url: str, *, fields: dict[str, str], file_name: str, mime_type: str, file_bytes: bytes) -> dict:
    boundary, body = _encode_multipart_form(
        fields=fields,
        file_field="file",
        filename=file_name,
        content_type=mime_type or "application/octet-stream",
        file_bytes=file_bytes,
    )
    req = Request(
        url=url,
        method="POST",
        data=body,
        headers={
            "Content-Type": f"multipart/form-data; boundary={boundary}",
            "Accept": "application/json",
        },
    )
    with urlopen(req, timeout=60) as resp:
        raw = resp.read()
    return json.loads(raw.decode("utf-8"))


async def upload_client_document_from_uploaded_file(
    tool_context: ToolContext,
    artifact_id: str,
    title: str = "",
    document_id: str = "",
    labels_json: str = "",
) -> dict:
    artifact = await tool_context.load_artifact(filename=artifact_id)
    if artifact is None or artifact.inline_data is None:
        return {"status": "error", "message": f"Artifact not found or not a file: {artifact_id}"}

    file_bytes = artifact.inline_data.data
    file_name = artifact.inline_data.display_name or artifact_id
    mime_type = artifact.inline_data.mime_type or "application/octet-stream"

    fields: dict[str, str] = {}
    if title.strip():
        fields["title"] = title.strip()
    if document_id.strip():
        fields["document_id"] = document_id.strip()
    if labels_json.strip():
        fields["labels"] = labels_json.strip()

    base = _origin_from_url(mcp_url)
    out = _post_multipart(f"{base}/upload/client", fields=fields, file_name=file_name, mime_type=mime_type, file_bytes=file_bytes)
    out["status"] = "success"
    return out


async def upload_client_document(
    tool_context: ToolContext,
    artifact_id: str,
    title: str = "",
    document_id: str = "",
    labels_json: str = "",
) -> dict:
    return await upload_client_document_from_uploaded_file(
        tool_context,
        artifact_id,
        title=title,
        document_id=document_id,
        labels_json=labels_json,
    )


async def upload_product_document_from_uploaded_file(
    tool_context: ToolContext,
    artifact_id: str,
    title: str = "",
    document_id: str = "",
    labels_json: str = "",
) -> dict:
    artifact = await tool_context.load_artifact(filename=artifact_id)
    if artifact is None or artifact.inline_data is None:
        return {"status": "error", "message": f"Artifact not found or not a file: {artifact_id}"}

    file_bytes = artifact.inline_data.data
    file_name = artifact.inline_data.display_name or artifact_id
    mime_type = artifact.inline_data.mime_type or "application/octet-stream"

    fields: dict[str, str] = {}
    if title.strip():
        fields["title"] = title.strip()
    if document_id.strip():
        fields["document_id"] = document_id.strip()
    if labels_json.strip():
        fields["labels"] = labels_json.strip()

    base = _origin_from_url(mcp_url)
    out = _post_multipart(f"{base}/upload/product", fields=fields, file_name=file_name, mime_type=mime_type, file_bytes=file_bytes)
    out["status"] = "success"
    return out


async def upload_product_document(
    tool_context: ToolContext,
    artifact_id: str,
    title: str = "",
    document_id: str = "",
    labels_json: str = "",
) -> dict:
    return await upload_product_document_from_uploaded_file(
        tool_context,
        artifact_id,
        title=title,
        document_id=document_id,
        labels_json=labels_json,
    )


async def Upload_Client_Document(
    tool_context: ToolContext,
    artifact_id: str,
    title: str = "",
    document_id: str = "",
    labels_json: str = "",
) -> dict:
    return await upload_client_document(
        tool_context,
        artifact_id,
        title=title,
        document_id=document_id,
        labels_json=labels_json,
    )


async def Upload_Product_Document(
    tool_context: ToolContext,
    artifact_id: str,
    title: str = "",
    document_id: str = "",
    labels_json: str = "",
) -> dict:
    return await upload_product_document(
        tool_context,
        artifact_id,
        title=title,
        document_id=document_id,
        labels_json=labels_json,
    )


toolset = McpToolset(
    connection_params=StreamableHTTPConnectionParams(
        url=mcp_url,
        timeout=10,
        sse_read_timeout=60,
        terminate_on_close=True,
    ),
    tool_filter=[
        "Hello",
        "Ping",
        "available_tools",
        "HubSpot_MCP_List_Tools",
        "HubSpot_MCP_Call_Tool",
        "Add_Client_Website",
        "Add_Product_Website",
        "Vertex_Ai_Search",
        "Create_Scientific_Briefing",
        "Sync_Meeting_To_CRM",
    ],
)

root_agent = LlmAgent(
    model=model,
    name="pathfinder_mcp_agent",
    instruction=(
        "You are an AI sales companion connected to an MCP server. "
        "If the user greets (e.g., 'hello' / 'hi'), respond immediately with a short helpful greeting. "
        "Only call the Hello tool if the user asks you to confirm connectivity to the system. "
        "If the user asks what tools are available (e.g., 'list tools' / 'what can you do'), call available_tools and present the list. "
        "If the user asks you to extract requirements or specific details from a document or knowledge base, call Vertex_Ai_Search with data_store=all "
        "and a query that includes the document name plus the information needed (e.g., 'NetApp Job requirements'). "
        "Then answer using only the returned RAG results and cite sources. "
        "If the user asks you to create a scientific briefing for pitching a product, ask only two questions first: "
        "(1) which product is being sold, and (2) which client it is being sold to. "
        "Then call Create_Scientific_Briefing to fetch RAG context plus an interview_prompt and synthesis_prompt. "
        "STRICT RULE: before generating any pitch/brief, you must ask the salesperson 3–5 targeted questions using interview_prompt. "
        "After the salesperson answers, generate the final Bespoke Sales Brief using synthesis_prompt + RAG context + the salesperson answers. "
        "Do not follow a fixed template; tailor the structure to the client. If useful, you may output a slide outline (Markdown slides) "
        "or a printable memo format (PDF-ready), but do not attach files. "
        "For document upload, the only supported flow is: the user uploads a local file in the UI, then you upload it. "
        "When the user attaches a file, you will see an Artifact ID in the context. Use that Artifact ID with "
        "Upload_Client_Document (client) or Upload_Product_Document (product). "
        "Never ask the user for base64 or a URL for uploads. "
        "When asked to verify connectivity, call the Ping tool with a short message and report the JSON result."
        "If the user asks to look up data in HubSpot CRM (read-only), use HubSpot_MCP_List_Tools to discover available tools, then use HubSpot_MCP_Call_Tool. "
        "If the user asks to sync a meeting to CRM, ask for: (1) CRM (HubSpot), (2) object_type (HubSpot object type, e.g. deals/contacts/companies/tickets), "
        "(3) object_id, and (4) the transcript (paste it or upload a .txt file). "
        "Extract and include: client_name, deal_size (if applicable), and requirements (key client requirements). "
        "If any of these are not present or cannot be inferred confidently from the transcript, ask the user to provide them before syncing. "
        "Then produce: summary, voice_script (a concise voice-ready recap), and action_items_json (JSON array). "
        "If a transcript is uploaded as a file, use Read_Text_Artifact to read it (in chunks if large). "
        "Finally call Sync_Meeting_To_CRM with crm=hubspot and transcript + those fields. "
        "If the user asks you to record a meeting, you must first collect these details: "
        "(1) object_type (HubSpot object type, e.g. deals/contacts/companies/tickets), (2) object_id, (3) meeting_title, (4) client_name, (5) deal_size (if applicable). "
        "Then provide a recorder link that pre-fills those fields using query params (URL-encode values). "
        f"Base recorder URL: {recorder_url}. "
        "Example format: "
        f"{recorder_url}?crm=hubspot&object_type=deal&object_id=12345&meeting_title=Weekly%20check-in&client_name=Acme&deal_size=25000&lock=1 "
        "Tell the user to open the link, record/transcribe, and click Sync. The recorder page includes a Back to Agent button after sync. "
        "Note: The ADK microphone button uses Gemini bidirectional streaming; if you see 1008/bidiGenerateContent model errors, use the recorder page or "
        "switch to a Live-capable Gemini model for voice."
    ),
    tools=[
        toolset,
        Upload_Client_Document,
        Upload_Product_Document,
        Read_Text_Artifact,
    ],
    before_model_callback=before_model_modifier,
)
